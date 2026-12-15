package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	// DefaultMemoryHighRatio sets pool parent cgroup MemoryHigh to 85% of pool_limit.
	DefaultMemoryHighRatio = 0.85
	// DefaultPoolRatio sets default pool_limit to 80% of host RAM when POOL_RAM_LIMIT is unset.
	DefaultPoolRatio = 0.80
	// DefaultPollInterval is the cgroup poll interval while waiting in the Admission Queue.
	DefaultPollInterval = 500 * time.Millisecond
	// DefaultCgroupRoot is the pool parent cgroup v2 directory.
	DefaultCgroupRoot = "/sys/fs/cgroup/agent-devcontainer"
	// DefaultSlotMemoryBytes is the default 2 GiB slot peak reservation.
	DefaultSlotMemoryBytes int64 = 2 * 1024 * 1024 * 1024
)

// Config configures the 3-layer RAM scheduler.
type Config struct {
	PoolLimitBytes  int64
	MemoryHighRatio float64
	CgroupRoot      string
	PollInterval    time.Duration
	MemReader       MemReader
}

type slotReservation struct {
	peakBytes  int64
	activeRefs int
}

type execWaiter struct {
	slotID    string
	peakBytes int64
	ch        chan struct{}
}

// Scheduler implements contracts.RAMScheduler with idle overcommit, per-slot
// reservation admission queuing, and Linux cgroups v2 MemoryHigh enforcement.
type Scheduler struct {
	cfg Config

	mu       sync.Mutex
	admitted map[string]*slotReservation
	waiters  []*execWaiter
}

var _ contracts.RAMScheduler = (*Scheduler)(nil)

// New creates a new 3-layer RAM Scheduler.
func New(cfg Config) *Scheduler {
	if cfg.CgroupRoot == "" {
		cfg.CgroupRoot = DefaultCgroupRoot
	}
	if cfg.MemoryHighRatio <= 0 || cfg.MemoryHighRatio > 1 {
		cfg.MemoryHighRatio = DefaultMemoryHighRatio
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.PoolLimitBytes <= 0 {
		cfg.PoolLimitBytes = detectDefaultPoolLimitBytes(cfg.CgroupRoot)
	}
	if cfg.MemReader == nil {
		cfg.MemReader = &cgroupMemReader{
			cgroupRoot: cfg.CgroupRoot,
		}
	}
	return &Scheduler{
		cfg:      cfg,
		admitted: make(map[string]*slotReservation),
	}
}

// EnsurePoolCgroup creates the pool parent cgroup directory and writes memory.high.
func (s *Scheduler) EnsurePoolCgroup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return wrapContextErr(err)
	}
	if err := os.MkdirAll(s.cfg.CgroupRoot, 0o755); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create pool cgroup directory %q", s.cfg.CgroupRoot), err)
	}
	memoryHigh := s.memoryHighBytes()
	highPath := filepath.Join(s.cfg.CgroupRoot, "memory.high")
	if err := os.WriteFile(highPath, []byte(strconv.FormatInt(memoryHigh, 10)), 0o644); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("write cgroup memory.high at %q", highPath), err)
	}
	return nil
}

// ValidateSlotPeak verifies that a slot's declared peak memory fits within pool_limit.
func (s *Scheduler) ValidateSlotPeak(peakBytes int64) error {
	if peakBytes < 0 {
		return contracts.NewError(contracts.ErrInvalidArgument, "slot peak memory must be non-negative")
	}
	if peakBytes > s.cfg.PoolLimitBytes {
		return contracts.NewError(
			contracts.ErrSlotExceedsPoolRAM,
			fmt.Sprintf("slot peak memory (%d bytes) exceeds pool RAM limit (%d bytes)", peakBytes, s.cfg.PoolLimitBytes),
		).WithHint("Lower hostRequirements.memory in devcontainer.json or increase POOL_RAM_LIMIT.")
	}
	return nil
}

// AdmitExec reserves RAM for slot_exec or build, incrementing activeRefs for
// already-admitted slots without double-counting, or queuing in FIFO order.
func (s *Scheduler) AdmitExec(ctx context.Context, slotID string, peakBytes int64) (func(), error) {
	if strings.TrimSpace(slotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if err := s.ValidateSlotPeak(peakBytes); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapContextErr(err)
	}

	s.mu.Lock()
	if res, ok := s.admitted[slotID]; ok && res.activeRefs > 0 {
		res.activeRefs++
		s.mu.Unlock()
		return s.makeRelease(slotID), nil
	}

	if len(s.waiters) == 0 && s.canAdmitLocked(ctx, peakBytes) {
		s.admitted[slotID] = &slotReservation{
			peakBytes:  peakBytes,
			activeRefs: 1,
		}
		s.mu.Unlock()
		return s.makeRelease(slotID), nil
	}

	w := &execWaiter{
		slotID:    slotID,
		peakBytes: peakBytes,
		ch:        make(chan struct{}, 1),
	}
	s.waiters = append(s.waiters, w)
	s.mu.Unlock()

	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			wasHead := len(s.waiters) > 0 && s.waiters[0] == w
			s.removeWaiterLocked(w)
			if wasHead && len(s.waiters) > 0 {
				signalWaiter(s.waiters[0])
			}
			s.mu.Unlock()
			return nil, wrapContextErr(ctx.Err())
		case <-w.ch:
		case <-ticker.C:
		}

		s.mu.Lock()
		if res, ok := s.admitted[slotID]; ok && res.activeRefs > 0 {
			wasHead := len(s.waiters) > 0 && s.waiters[0] == w
			s.removeWaiterLocked(w)
			res.activeRefs++
			if wasHead && len(s.waiters) > 0 {
				signalWaiter(s.waiters[0])
			}
			s.mu.Unlock()
			return s.makeRelease(slotID), nil
		}
		if len(s.waiters) > 0 && s.waiters[0] == w && s.canAdmitLocked(ctx, peakBytes) {
			s.waiters = s.waiters[1:]
			s.admitted[slotID] = &slotReservation{
				peakBytes:  peakBytes,
				activeRefs: 1,
			}
			if len(s.waiters) > 0 {
				signalWaiter(s.waiters[0])
			}
			s.mu.Unlock()
			return s.makeRelease(slotID), nil
		}
		s.mu.Unlock()
	}
}

// Snapshot returns current RAM telemetry and the number of queued callers.
func (s *Scheduler) Snapshot(ctx context.Context) (contracts.RAMTelemetryV1, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	admittedPeak := s.admittedPeakBytesLocked()
	liveUsed := s.readLivePoolUsedLocked(ctx)
	effectiveUsed := liveUsed
	if admittedPeak > effectiveUsed {
		effectiveUsed = admittedPeak
	}

	return contracts.RAMTelemetryV1{
		PoolLimitBytes:    s.cfg.PoolLimitBytes,
		PoolUsedBytes:     effectiveUsed,
		MemoryHighBytes:   s.memoryHighBytes(),
		AdmittedPeakBytes: admittedPeak,
	}, len(s.waiters), nil
}

func (s *Scheduler) memoryHighBytes() int64 {
	return int64(float64(s.cfg.PoolLimitBytes) * s.cfg.MemoryHighRatio)
}

func (s *Scheduler) admittedPeakBytesLocked() int64 {
	var total int64
	for _, res := range s.admitted {
		if res.activeRefs > 0 {
			total += res.peakBytes
		}
	}
	return total
}

func (s *Scheduler) readLivePoolUsedLocked(ctx context.Context) int64 {
	if s.cfg.MemReader == nil {
		return 0
	}
	used, err := s.cfg.MemReader.ReadPoolUsedBytes(ctx)
	if err != nil || used < 0 {
		return 0
	}
	return used
}

func (s *Scheduler) effectiveUsedLocked(ctx context.Context) int64 {
	admitted := s.admittedPeakBytesLocked()
	live := s.readLivePoolUsedLocked(ctx)
	if live > admitted {
		return live
	}
	return admitted
}

func (s *Scheduler) canAdmitLocked(ctx context.Context, peakBytes int64) bool {
	return s.effectiveUsedLocked(ctx)+peakBytes <= s.cfg.PoolLimitBytes
}

func (s *Scheduler) makeRelease(slotID string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()

			res, ok := s.admitted[slotID]
			if !ok {
				return
			}
			res.activeRefs--
			if res.activeRefs <= 0 {
				delete(s.admitted, slotID)
				if len(s.waiters) > 0 {
					signalWaiter(s.waiters[0])
				}
			}
		})
	}
}

func (s *Scheduler) removeWaiterLocked(target *execWaiter) {
	for i, w := range s.waiters {
		if w == target {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			return
		}
	}
}

func signalWaiter(w *execWaiter) {
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

func wrapContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return contracts.WrapError(contracts.ErrTimeout, "RAM admission timed out", err)
	}
	return contracts.WrapError(contracts.ErrCallerCancelled, "RAM admission cancelled", err)
}
