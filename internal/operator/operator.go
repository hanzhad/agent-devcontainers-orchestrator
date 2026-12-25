package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultIdleLimitSec          int64 = 7200
	defaultEphemeralIdleLimitSec int64 = 900
	defaultLogsTail                    = 200
)

// LeaseStore defines the narrow lease telemetry and admin interface consumed by OperatorService.
type LeaseStore interface {
	ListLeases(ctx context.Context) ([]contracts.LeaseRecord, error)
	GetLease(ctx context.Context, slotID string) (*contracts.LeaseRecord, error)
	IsPaused() bool
	SetPaused(paused bool) error
	GetQuotas() map[string]int
	SetQuota(holderPrefix string, maxSlots *int) (map[string]int, error)
	CleanersStatus() contracts.CleanersTelemetryV1
}

// AuthReader inspects RAM credential unlock state for operator telemetry.
type AuthReader interface {
	IsRAMUnlocked(kind contracts.SecretKind, key string) bool
}

// LogsReader fetches container logs for a slot container.
type LogsReader interface {
	ContainerLogs(ctx context.Context, containerID string, service string, tail int) (string, error)
}

// ContainerRAMReader optionally inspects live memory usage for a running slot container.
type ContainerRAMReader interface {
	ReadContainerMemoryBytes(ctx context.Context, containerID string, cgroupPath string) int64
}

// ContainerMemoryPeakReader optionally reads the observed historical memory peak (cgroups v2 memory.peak).
type ContainerMemoryPeakReader interface {
	ReadContainerMemoryPeakBytes(ctx context.Context, containerID string, cgroupPath string) int64
}

type dockerLogsReader struct {
	dockerBin string
}

func (d dockerLogsReader) ContainerLogs(ctx context.Context, containerID string, _ string, tail int) (string, error) {
	if containerID == "" {
		return "", contracts.NewError(contracts.ErrInvalidState, "slot has no container ID")
	}
	if tail <= 0 {
		tail = defaultLogsTail
	}
	bin := d.dockerBin
	if bin == "" {
		bin = "docker"
	}
	cmd := exec.CommandContext(ctx, bin, "logs", "--tail", strconv.Itoa(tail), containerID)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker logs failed: %s", strings.TrimSpace(errBuf.String())), err)
	}
	if errBuf.Len() > 0 {
		if outBuf.Len() > 0 {
			outBuf.WriteByte('\n')
		}
		outBuf.Write(errBuf.Bytes())
	}
	return outBuf.String(), nil
}

// Dependencies configures the OperatorService implementation.
type Dependencies struct {
	StateDir              string
	DockerBin             string
	Lease                 LeaseStore
	RAM                   contracts.RAMScheduler
	Cache                 contracts.CachePruner
	Rescue                contracts.RescueManager
	Auth                  AuthReader
	Logs                  LogsReader
	ContainerRAM          ContainerRAMReader
	IdleLimitSec            int64
	EphemeralIdleLimitSec   int64
	StandardParkedMaxAgeSec int64
	MaxParkedSlots          int
	DedicatedMaxActive      int
	DedicatedMaxTotal       int
	DedicatedDefaultTTLSec  int64
	DedicatedMaxTTLSec      int64
	Now                     func() time.Time
}

// Service implements contracts.OperatorService returning versioned v1 JSON telemetry and controls.
type Service struct {
	deps Dependencies
}

// New constructs a new OperatorService.
func New(deps Dependencies) *Service {
	if deps.IdleLimitSec <= 0 {
		deps.IdleLimitSec = defaultIdleLimitSec
	}
	if deps.EphemeralIdleLimitSec <= 0 {
		deps.EphemeralIdleLimitSec = defaultEphemeralIdleLimitSec
	}
	if deps.Logs == nil {
		deps.Logs = dockerLogsReader{dockerBin: deps.DockerBin}
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Service{deps: deps}
}

// PoolStatus returns the full versioned v1 pool telemetry snapshot.
func (s *Service) PoolStatus(ctx context.Context, projectFilter string) (*contracts.PoolStatusV1, error) {
	return s.PoolStatusFiltered(ctx, contracts.StatusRequest{Project: projectFilter})
}

// PoolStatusFiltered returns a versioned v1 pool telemetry snapshot filtered by project and/or slot_id.
func (s *Service) PoolStatusFiltered(ctx context.Context, req contracts.StatusRequest) (*contracts.PoolStatusV1, error) {
	projectFilter := strings.TrimSpace(req.Project)
	slotFilter := strings.TrimSpace(req.SlotID)
	now := s.deps.Now().UTC()

	var ramTel contracts.RAMTelemetryV1
	var execQueueDepth int
	var poolCPULimit float64
	if s.deps.RAM != nil {
		var err error
		ramTel, execQueueDepth, err = s.deps.RAM.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		poolCPULimit = s.deps.RAM.PoolCPULimit()
	}

	var cacheTel contracts.CacheTelemetryV1
	if s.deps.Cache != nil {
		var err error
		cacheTel, err = s.deps.Cache.Telemetry(ctx)
		if err != nil {
			return nil, err
		}
	}

	var paused bool
	quotas := map[string]int{}
	var cleaners contracts.CleanersTelemetryV1

	if s.deps.Lease != nil {
		paused = s.deps.Lease.IsPaused()
		if q := s.deps.Lease.GetQuotas(); q != nil {
			quotas = q
		}
		cleaners = s.deps.Lease.CleanersStatus()
	}

	reqProfile, _ := contracts.ProfileAuthFromContext(ctx)

	if slotFilter != "" {
		slots := []contracts.SlotTelemetryV1{}
		projects := []contracts.ProjectTelemetryV1{}
		dedicatedTel := s.buildDedicatedTelemetry(0, 0, ramTel)
		if s.deps.Lease != nil {
			allLeases, lErr := s.deps.Lease.ListLeases(ctx)
			if lErr != nil {
				return nil, lErr
			}
			for _, l := range allLeases {
				if l.IsDedicated() {
					if contracts.IsDedicatedActiveState(l.State) {
						dedicatedTel.ActiveCount++
					}
					if contracts.IsDedicatedTotalState(l.State) {
						dedicatedTel.TotalCount++
					}
				}
			}
			lease, err := s.deps.Lease.GetLease(ctx, slotFilter)
			if err != nil {
				if !contracts.IsCode(err, contracts.ErrSlotNotFound) {
					return nil, err
				}
			} else if lease != nil && lease.State != contracts.SlotStateRemoved && matchesProjectFilter(*lease, projectFilter) {
				slots = append(slots, s.buildSlotTelemetry(ctx, *lease, now))
				if lease.ProjectKey != "" {
					p := contracts.ProjectTelemetryV1{
						ProjectKey:   lease.ProjectKey,
						ProjectLabel: lease.ProjectLabel,
						RepoRoot:     lease.RepoRoot,
					}
					if lease.State == contracts.SlotStateActive {
						p.ActiveSlots = 1
					} else if lease.State == contracts.SlotStateParked {
						p.ParkedSlots = 1
					}
					prof := lease.Profile
					if reqProfile != nil {
						prof = reqProfile
					}
					if prof != nil {
						populateAuthTelemetryFromProfile(&p, prof, s.deps.Auth)
					}
					projects = append(projects, p)
				}
			}
		}

		return &contracts.PoolStatusV1{
			Version:                 contracts.OperatorAPIVersion,
			Paused:                  paused,
			IdleLimitSec:            s.deps.IdleLimitSec,
			EphemeralIdleLimitSec:   s.deps.EphemeralIdleLimitSec,
			StandardParkedMaxAgeSec: s.deps.StandardParkedMaxAgeSec,
			MaxParkedSlots:          s.deps.MaxParkedSlots,
			Dedicated:               dedicatedTel,
			PoolCPULimit:            poolCPULimit,
			RAM:                     ramTel,
			ExecQueueDepth:          execQueueDepth,
			Caches:                  cacheTel,
			Cleaners:                cleaners,
			HolderQuotas:            quotas,
			Slots:                   slots,
			Projects:                projects,
		}, nil
	}

	var leases []contracts.LeaseRecord
	if s.deps.Lease != nil {
		var err error
		leases, err = s.deps.Lease.ListLeases(ctx)
		if err != nil {
			return nil, err
		}
	}

	projMap := s.loadRegisteredProjects()
	projLeaseProfiles := make(map[string]contracts.LeaseRecord)
	slots := make([]contracts.SlotTelemetryV1, 0, len(leases))
	dedicatedActive := 0
	dedicatedTotal := 0

	for _, l := range leases {
		if l.IsDedicated() {
			if contracts.IsDedicatedActiveState(l.State) {
				dedicatedActive++
			}
			if contracts.IsDedicatedTotalState(l.State) {
				dedicatedTotal++
			}
		}
		if l.ProjectKey != "" {
			p := projMap[l.ProjectKey]
			if p.ProjectKey == "" {
				p = contracts.ProjectTelemetryV1{
					ProjectKey:   l.ProjectKey,
					ProjectLabel: l.ProjectLabel,
					RepoRoot:     l.RepoRoot,
				}
			} else {
				if p.ProjectLabel == "" {
					p.ProjectLabel = l.ProjectLabel
				}
				if p.RepoRoot == "" {
					p.RepoRoot = l.RepoRoot
				}
			}
			if l.State == contracts.SlotStateActive {
				p.ActiveSlots++
			} else if l.State == contracts.SlotStateParked {
				p.ParkedSlots++
			}
			projMap[l.ProjectKey] = p
			if l.Profile != nil {
				if prev, exists := projLeaseProfiles[l.ProjectKey]; !exists || preferLeaseProfile(prev, l) {
					projLeaseProfiles[l.ProjectKey] = l
				}
			}
		}

		if l.State == contracts.SlotStateRemoved {
			continue
		}
		if !matchesProjectFilter(l, projectFilter) {
			continue
		}

		slots = append(slots, s.buildSlotTelemetry(ctx, l, now))
	}

	sort.Slice(slots, func(i, j int) bool {
		return slots[i].SlotID < slots[j].SlotID
	})

	projects := make([]contracts.ProjectTelemetryV1, 0, len(projMap))
	for _, p := range projMap {
		matchesFilter := projectFilter != "" && (p.ProjectKey == projectFilter || p.ProjectLabel == projectFilter || p.RepoRoot == projectFilter)
		if projectFilter != "" && !matchesFilter {
			continue
		}
		var prof *contracts.ProjectProfile
		if rec, ok := projLeaseProfiles[p.ProjectKey]; ok {
			prof = rec.Profile
		}
		if reqProfile != nil && matchesFilter {
			prof = reqProfile
		}
		if prof != nil {
			populateAuthTelemetryFromProfile(&p, prof, s.deps.Auth)
		}
		projects = append(projects, p)
	}
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].ProjectLabel == projects[j].ProjectLabel {
			return projects[i].ProjectKey < projects[j].ProjectKey
		}
		return projects[i].ProjectLabel < projects[j].ProjectLabel
	})

	return &contracts.PoolStatusV1{
		Version:                 contracts.OperatorAPIVersion,
		Paused:                  paused,
		IdleLimitSec:            s.deps.IdleLimitSec,
		EphemeralIdleLimitSec:   s.deps.EphemeralIdleLimitSec,
		StandardParkedMaxAgeSec: s.deps.StandardParkedMaxAgeSec,
		MaxParkedSlots:          s.deps.MaxParkedSlots,
		Dedicated:               s.buildDedicatedTelemetry(dedicatedActive, dedicatedTotal, ramTel),
		PoolCPULimit:            poolCPULimit,
		RAM:                     ramTel,
		ExecQueueDepth:          execQueueDepth,
		Caches:                  cacheTel,
		Cleaners:                cleaners,
		HolderQuotas:            quotas,
		Slots:                   slots,
		Projects:                projects,
	}, nil
}

func (s *Service) buildDedicatedTelemetry(activeCount, totalCount int, ramTel contracts.RAMTelemetryV1) *contracts.DedicatedTelemetryV1 {
	return &contracts.DedicatedTelemetryV1{
		ActiveCount:      activeCount,
		TotalCount:       totalCount,
		MaxActive:        s.deps.DedicatedMaxActive,
		MaxTotal:         s.deps.DedicatedMaxTotal,
		ReservedRAMBytes: ramTel.DedicatedReservedBytes,
		MaxRAMBytes:      ramTel.DedicatedMaxRAMBytes,
		DefaultTTLSec:    s.deps.DedicatedDefaultTTLSec,
		MaxTTLSec:        s.deps.DedicatedMaxTTLSec,
	}
}

func (s *Service) buildSlotTelemetry(ctx context.Context, l contracts.LeaseRecord, now time.Time) contracts.SlotTelemetryV1 {
	branches := make(map[string]string, len(l.Repos))
	primaryBranch := ""
	for _, r := range l.Repos {
		if r.Branch != "" {
			branches[r.Name] = r.Branch
			if primaryBranch == "" || r.Name == l.MainRepoName {
				primaryBranch = r.Branch
			}
		}
	}

	var ramCur int64
	var ramObservedPeak int64
	if s.deps.ContainerRAM != nil && l.PrimaryContainerID != "" {
		ramCur = s.deps.ContainerRAM.ReadContainerMemoryBytes(ctx, l.PrimaryContainerID, l.CgroupPath)
		if pr, ok := s.deps.ContainerRAM.(ContainerMemoryPeakReader); ok {
			ramObservedPeak = pr.ReadContainerMemoryPeakBytes(ctx, l.PrimaryContainerID, l.CgroupPath)
		}
	}

	ageSec := int64(0)
	if !l.CreatedAt.IsZero() {
		ageSec = int64(now.Sub(l.CreatedAt).Seconds())
		if ageSec < 0 {
			ageSec = 0
		}
	}

	return contracts.SlotTelemetryV1{
		SlotID:               l.SlotID,
		ProjectKey:           l.ProjectKey,
		ProjectLabel:         l.ProjectLabel,
		RepoRoot:             l.RepoRoot,
		State:                l.State,
		Holder:               l.Holder,
		SessionSHA256:        l.SessionSHA256,
		Ephemeral:            l.Ephemeral,
		SlotClass:            l.EffectiveClass(),
		CreatedAt:            l.CreatedAt,
		LastActivityAt:       l.LastActivityAt,
		ParkedAt:             copyTimePtr(l.ParkedAt),
		ExpiresAt:            copyTimePtr(l.ExpiresAt),
		LeaseAgeSec:          ageSec,
		Branch:               primaryBranch,
		Branches:             branches,
		RAMCurrentBytes:      ramCur,
		RAMObservedPeakBytes: ramObservedPeak,
		RAMPeakBytes:         l.RAMPeakBytes,
		RAMLimitBytes:        l.RAMLimitBytes,
		ForwardPorts:         copyStringMap(l.ForwardPorts),
		AllowedHosts:         append([]string(nil), l.AllowedHosts...),
		Repos:                append([]contracts.RepoStatus(nil), l.Repos...),
	}
}

// Logs fetches container logs for the target slot.
func (s *Service) Logs(ctx context.Context, req contracts.OperatorLogsRequest) (*contracts.LogsResponseV1, error) {
	if strings.TrimSpace(req.SlotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	if s.deps.Lease == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "lease store is not configured")
	}
	lease, err := s.deps.Lease.GetLease(ctx, req.SlotID)
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}

	containerID := lease.PrimaryContainerID
	if strings.EqualFold(req.Service, "gateway") {
		containerID = lease.GatewayContainerID
	}
	if containerID == "" {
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q has no running container for service %q", req.SlotID, req.Service))
	}

	logs, err := s.deps.Logs.ContainerLogs(ctx, containerID, req.Service, req.Tail)
	if err != nil {
		return nil, err
	}
	return &contracts.LogsResponseV1{
		Version: contracts.OperatorAPIVersion,
		SlotID:  req.SlotID,
		Service: req.Service,
		Logs:    logs,
	}, nil
}

// SetPaused toggles the global server pause flag and returns the updated PoolStatusV1.
func (s *Service) SetPaused(ctx context.Context, paused bool) (*contracts.PoolStatusV1, error) {
	if s.deps.Lease == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "lease store is not configured")
	}
	if err := s.deps.Lease.SetPaused(paused); err != nil {
		return nil, err
	}
	return s.PoolStatus(ctx, "")
}

// GetQuotas returns the current holder quota map.
func (s *Service) GetQuotas(_ context.Context) (*contracts.QuotaResponseV1, error) {
	if s.deps.Lease == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "lease store is not configured")
	}
	quotas := s.deps.Lease.GetQuotas()
	if quotas == nil {
		quotas = map[string]int{}
	}
	return &contracts.QuotaResponseV1{
		Version:      contracts.OperatorAPIVersion,
		HolderQuotas: quotas,
	}, nil
}

// SetQuota updates or deletes a holder prefix quota.
func (s *Service) SetQuota(_ context.Context, holderPrefix string, maxSlots *int) (*contracts.QuotaResponseV1, error) {
	if strings.TrimSpace(holderPrefix) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "holder_prefix is required")
	}
	if maxSlots != nil && *maxSlots < 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "max_slots cannot be negative")
	}
	if s.deps.Lease == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "lease store is not configured")
	}
	quotas, err := s.deps.Lease.SetQuota(strings.TrimSpace(holderPrefix), maxSlots)
	if err != nil {
		return nil, err
	}
	if quotas == nil {
		quotas = map[string]int{}
	}
	return &contracts.QuotaResponseV1{
		Version:      contracts.OperatorAPIVersion,
		HolderQuotas: quotas,
	}, nil
}

// PruneCaches triggers an immediate synchronous or asynchronous cache prune pass.
func (s *Service) PruneCaches(ctx context.Context, wait bool) (*contracts.CachePruneResponseV1, error) {
	if s.deps.Cache == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "cache pruner is not configured")
	}
	if wait {
		resp, err := s.deps.Cache.PruneNow(ctx)
		if err != nil {
			return nil, err
		}
		resp.Version = contracts.OperatorAPIVersion
		return &resp, nil
	}
	s.deps.Cache.TriggerAsync(ctx)
	return &contracts.CachePruneResponseV1{
		Version:   contracts.OperatorAPIVersion,
		Triggered: true,
		Completed: false,
	}, nil
}

type labelClaimFile struct {
	ProjectKey    string `json:"project_key"`
	ProjectLabel  string `json:"project_label"`
	CanonicalRoot string `json:"canonical_root"`
}

func (s *Service) loadRegisteredProjects() map[string]contracts.ProjectTelemetryV1 {
	out := make(map[string]contracts.ProjectTelemetryV1)
	if s.deps.StateDir == "" {
		return out
	}
	labelsDir := filepath.Join(s.deps.StateDir, "labels")
	entries, err := os.ReadDir(labelsDir)
	if err != nil {
		return out
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(labelsDir, ent.Name()))
		if err != nil {
			continue
		}
		var claim labelClaimFile
		if err := json.Unmarshal(raw, &claim); err != nil || claim.ProjectKey == "" {
			continue
		}
		out[claim.ProjectKey] = contracts.ProjectTelemetryV1{
			ProjectKey:   claim.ProjectKey,
			ProjectLabel: claim.ProjectLabel,
			RepoRoot:     claim.CanonicalRoot,
		}
	}
	return out
}

func populateAuthTelemetryFromProfile(p *contracts.ProjectTelemetryV1, prof *contracts.ProjectProfile, auth AuthReader) {
	if p == nil || prof == nil {
		return
	}
	p.AuthMode = prof.Auth
	p.SecretSource = prof.SecretSource
	if prof.SecretSource == contracts.SecretSourceRAM {
		p.SecretKey = prof.SecretKey
		if auth != nil && prof.SecretKey != "" {
			p.RAMUnlocked = auth.IsRAMUnlocked(contracts.SecretKindForge, prof.SecretKey)
		}
	} else {
		p.SecretKey, p.RAMUnlocked = "", false
	}
	if prof.Auth == contracts.AuthModeToken {
		p.SigningSource = prof.SigningSource
		if prof.SigningSource == contracts.SigningSourceRAM {
			p.SigningKey = prof.SigningKey
			if auth != nil && prof.SigningKey != "" {
				p.SigningUnlocked = auth.IsRAMUnlocked(contracts.SecretKindSigning, prof.SigningKey)
			}
		} else {
			p.SigningKey, p.SigningUnlocked = "", false
		}
	} else {
		p.SigningSource, p.SigningKey, p.SigningUnlocked = "", "", false
	}
}

func leaseProfileRank(st contracts.SlotState) int {
	switch st {
	case contracts.SlotStateActive, contracts.SlotStateCreating, contracts.SlotStateReleasing, contracts.SlotStateEvicting:
		return 3
	case contracts.SlotStateParked:
		return 2
	default:
		return 1
	}
}

func preferLeaseProfile(cur, cand contracts.LeaseRecord) bool {
	cr, nr := leaseProfileRank(cur.State), leaseProfileRank(cand.State)
	if nr != cr {
		return nr > cr
	}
	if !cand.LastActivityAt.Equal(cur.LastActivityAt) {
		return cand.LastActivityAt.After(cur.LastActivityAt)
	}
	return cand.CreatedAt.After(cur.CreatedAt)
}

func matchesProjectFilter(l contracts.LeaseRecord, filter string) bool {
	f := strings.TrimSpace(filter)
	if f == "" {
		return true
	}
	return l.ProjectKey == f || l.ProjectLabel == f || l.RepoRoot == f
}

func copyTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
