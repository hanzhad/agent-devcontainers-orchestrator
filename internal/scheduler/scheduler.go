package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	PoolLimitBytes       int64
	DedicatedMaxRAMBytes int64
	PoolCPULimit         float64
	MemoryHighRatio      float64
	CgroupRoot           string
	PollInterval         time.Duration
	MemReader            MemReader
	OnCapacityChange     func()
}

// ParseCPULimit parses POOL_CPU_LIMIT into CPU cores (0 means unlimited).
func ParseCPULimit(raw string) (float64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	cores, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(cores) || math.IsInf(cores, 0) || cores <= 0 || cores > 1e6 || int64(cores*100000) < 1000 {
		return 0, fmt.Errorf("invalid POOL_CPU_LIMIT %q: must be a finite number between 0.01 and 1000000", raw)
	}
	return cores, nil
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

	mu        sync.Mutex
	admitted  map[string]*slotReservation
	dedicated map[string]int64
	waiters   []*execWaiter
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
	if cfg.DedicatedMaxRAMBytes <= 0 {
		cfg.DedicatedMaxRAMBytes = cfg.PoolLimitBytes / 2
	}
	if cfg.MemReader == nil {
		cfg.MemReader = &cgroupMemReader{
			cgroupRoot: cfg.CgroupRoot,
		}
	}
	return &Scheduler{
		cfg:       cfg,
		admitted:  make(map[string]*slotReservation),
		dedicated: make(map[string]int64),
	}
}

// SetOnCapacityChange registers a callback invoked (outside locks) whenever reserved RAM is released.
func (s *Scheduler) SetOnCapacityChange(fn func()) {
	s.mu.Lock()
	s.cfg.OnCapacityChange = fn
	s.mu.Unlock()
}

// DedicatedMaxRAMBytes returns the configured RAM cap for dedicated slots (default 50% of pool limit).
func (s *Scheduler) DedicatedMaxRAMBytes() int64 {
	return s.cfg.DedicatedMaxRAMBytes
}

// DedicatedReservedBytes returns the total RAM currently reserved by dedicated slots.
func (s *Scheduler) DedicatedReservedBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dedicatedReservedBytesLocked()
}

// ReserveDedicated reserves RAM for a dedicated slot against DedicatedMaxRAMBytes and PoolLimitBytes.
func (s *Scheduler) ReserveDedicated(slotID string, peakBytes int64) error {
	id := strings.TrimSpace(slotID)
	if id == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if peakBytes < 0 {
		return contracts.NewError(contracts.ErrInvalidArgument, "dedicated slot peak memory must be non-negative")
	}
	if peakBytes > s.cfg.PoolLimitBytes {
		return contracts.NewError(
			contracts.ErrSlotExceedsPoolRAM,
			fmt.Sprintf("dedicated slot peak memory (%d bytes) exceeds pool RAM limit (%d bytes)", peakBytes, s.cfg.PoolLimitBytes),
		)
	}
	if s.cfg.DedicatedMaxRAMBytes > 0 && peakBytes > s.cfg.DedicatedMaxRAMBytes {
		return contracts.NewError(
			contracts.ErrSlotExceedsPoolRAM,
			fmt.Sprintf("dedicated slot peak memory (%d bytes) exceeds DEDICATED_MAX_RAM_BYTES (%d bytes)", peakBytes, s.cfg.DedicatedMaxRAMBytes),
		)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.dedicated[id]
	newTotal := s.dedicatedReservedBytesLocked() - prev + peakBytes
	if s.cfg.DedicatedMaxRAMBytes > 0 && newTotal > s.cfg.DedicatedMaxRAMBytes {
		err := contracts.NewError(
			contracts.ErrQuotaExceeded,
			fmt.Sprintf("dedicated RAM budget exceeded: %d > %d bytes", newTotal, s.cfg.DedicatedMaxRAMBytes),
		)
		err.Retryable = true
		return err
	}
	admittedStandard := s.admittedStandardPeakBytesWithOverrideLocked(id, peakBytes)
	if newTotal+admittedStandard > s.cfg.PoolLimitBytes {
		err := contracts.NewError(
			contracts.ErrQuotaExceeded,
			fmt.Sprintf("pool RAM budget exceeded: dedicated (%d) + standard (%d) > %d bytes", newTotal, admittedStandard, s.cfg.PoolLimitBytes),
		)
		err.Retryable = true
		return err
	}
	s.dedicated[id] = peakBytes
	return nil
}

// ReleaseDedicated releases the RAM reservation for a dedicated slot and wakes waiters.
func (s *Scheduler) ReleaseDedicated(slotID string) {
	id := strings.TrimSpace(slotID)
	s.mu.Lock()
	_, ok := s.dedicated[id]
	var cb func()
	if ok {
		delete(s.dedicated, id)
		if len(s.waiters) > 0 {
			signalWaiter(s.waiters[0])
		}
		cb = s.cfg.OnCapacityChange
	}
	s.mu.Unlock()
	if ok && cb != nil {
		cb()
	}
}

// ReconcileDedicated replaces the dedicated reservation map with the supplied active slot snapshot.
func (s *Scheduler) ReconcileDedicated(active map[string]int64) {
	next := make(map[string]int64, len(active))
	var nextTotal int64
	for id, peak := range active {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" && peak > 0 {
			next[trimmed] = peak
			nextTotal += peak
		}
	}
	s.mu.Lock()
	prevTotal := s.dedicatedReservedBytesLocked()
	s.dedicated = next
	decreased := nextTotal < prevTotal
	if len(s.waiters) > 0 {
		signalWaiter(s.waiters[0])
	}
	cb := s.cfg.OnCapacityChange
	s.mu.Unlock()
	if decreased && cb != nil {
		cb()
	}
}

// EnsurePoolCgroup creates the pool parent cgroup directory and writes memory.high and optional cpu.max.
func (s *Scheduler) EnsurePoolCgroup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return wrapContextErr(err)
	}
	controllers := []string{"memory"}
	if s.cfg.PoolCPULimit > 0 {
		controllers = append(controllers, "cpu")
	}
	parentDir := filepath.Dir(filepath.Clean(s.cfg.CgroupRoot))
	if parentDir != "" && parentDir != "." && parentDir != s.cfg.CgroupRoot {
		if err := enableSubtreeControllers(parentDir, controllers); err != nil {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("enable cgroup subtree_control in %q", parentDir), err)
		}
	}
	if err := os.MkdirAll(s.cfg.CgroupRoot, 0o755); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create pool cgroup directory %q", s.cfg.CgroupRoot), err)
	}
	if err := enableSubtreeControllers(s.cfg.CgroupRoot, controllers); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("enable cgroup subtree_control in %q", s.cfg.CgroupRoot), err)
	}
	memoryHigh := s.memoryHighBytes()
	highPath := filepath.Join(s.cfg.CgroupRoot, "memory.high")
	if err := os.WriteFile(highPath, []byte(strconv.FormatInt(memoryHigh, 10)), 0o644); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("write cgroup memory.high at %q", highPath), err)
	}
	if s.cfg.PoolCPULimit > 0 {
		quota := int64(math.Round(s.cfg.PoolCPULimit * 100000))
		if quota < 1000 {
			quota = 1000
		}
		cpuMaxPath := filepath.Join(s.cfg.CgroupRoot, "cpu.max")
		if err := os.WriteFile(cpuMaxPath, []byte(fmt.Sprintf("%d 100000", quota)), 0o644); err != nil {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("write cgroup cpu.max at %q", cpuMaxPath), err)
		}
	}
	return nil
}

// CgroupRoot returns the configured pool parent cgroup v2 directory.
func (s *Scheduler) CgroupRoot() string {
	return s.cfg.CgroupRoot
}

// PoolCPULimit returns the configured pool CPU limit in cores (0 means unlimited).
func (s *Scheduler) PoolCPULimit() float64 {
	return s.cfg.PoolCPULimit
}

// ValidateSlotCPU verifies that a slot's declared CPU request fits within PoolCPULimit.
func (s *Scheduler) ValidateSlotCPU(cpus float64) error {
	if math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus < 0 {
		return contracts.NewError(contracts.ErrInvalidArgument, "slot CPU limit must be finite and non-negative")
	}
	if s.cfg.PoolCPULimit > 0 && cpus > s.cfg.PoolCPULimit {
		return contracts.NewError(
			contracts.ErrSlotExceedsPoolCPU,
			fmt.Sprintf("slot CPU limit (%g cores) exceeds pool CPU limit (%g cores)", cpus, s.cfg.PoolCPULimit),
		).WithHint("Lower hostRequirements.cpus in devcontainer.json or increase POOL_CPU_LIMIT.")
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

	if len(s.waiters) == 0 && s.canAdmitLocked(ctx, slotID, peakBytes) {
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
		if len(s.waiters) > 0 && s.waiters[0] == w && s.canAdmitLocked(ctx, slotID, peakBytes) {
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
		PoolLimitBytes:         s.cfg.PoolLimitBytes,
		PoolUsedBytes:          effectiveUsed,
		MemoryHighBytes:        s.memoryHighBytes(),
		AdmittedPeakBytes:      admittedPeak,
		DedicatedReservedBytes: s.dedicatedReservedBytesLocked(),
		DedicatedMaxRAMBytes:   s.cfg.DedicatedMaxRAMBytes,
	}, len(s.waiters), nil
}

func (s *Scheduler) memoryHighBytes() int64 {
	return int64(float64(s.cfg.PoolLimitBytes) * s.cfg.MemoryHighRatio)
}

func (s *Scheduler) dedicatedReservedBytesLocked() int64 {
	var total int64
	for _, peak := range s.dedicated {
		total += peak
	}
	return total
}

func (s *Scheduler) admittedStandardPeakBytesLocked() int64 {
	return s.admittedStandardPeakBytesWithOverrideLocked("", 0)
}

func (s *Scheduler) admittedStandardPeakBytesWithOverrideLocked(overrideID string, overridePeak int64) int64 {
	var total int64
	for id, res := range s.admitted {
		if res.activeRefs <= 0 {
			continue
		}
		if overrideID != "" && id == overrideID {
			if res.peakBytes > overridePeak {
				total += res.peakBytes - overridePeak
			}
			continue
		}
		if dedReserved, isDed := s.dedicated[id]; isDed {
			if res.peakBytes > dedReserved {
				total += res.peakBytes - dedReserved
			}
		} else {
			total += res.peakBytes
		}
	}
	return total
}

func (s *Scheduler) admittedPeakBytesLocked() int64 {
	return s.dedicatedReservedBytesLocked() + s.admittedStandardPeakBytesLocked()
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

func (s *Scheduler) canAdmitLocked(ctx context.Context, slotID string, peakBytes int64) bool {
	dedicatedReserved := s.dedicatedReservedBytesLocked()
	admittedStandard := s.admittedStandardPeakBytesLocked()
	liveUsed := s.readLivePoolUsedLocked(ctx)
	needed := peakBytes
	if reserved, isDed := s.dedicated[slotID]; isDed {
		needed = peakBytes - reserved
		if needed < 0 {
			needed = 0
		}
	}
	return dedicatedReserved+admittedStandard+needed <= s.cfg.PoolLimitBytes &&
		liveUsed+needed <= s.cfg.PoolLimitBytes
}

func (s *Scheduler) makeRelease(slotID string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			res, ok := s.admitted[slotID]
			if !ok {
				s.mu.Unlock()
				return
			}
			var cb func()
			released := false
			res.activeRefs--
			if res.activeRefs <= 0 {
				delete(s.admitted, slotID)
				released = true
				if len(s.waiters) > 0 {
					signalWaiter(s.waiters[0])
				}
				cb = s.cfg.OnCapacityChange
			}
			s.mu.Unlock()
			if released && cb != nil {
				cb()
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
