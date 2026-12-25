package contracts

import "time"

// OperatorAPIVersion is the current stable version of the Operator & Telemetry JSON API.
const OperatorAPIVersion = "v1"

// PoolStatusV1 is the top-level versioned JSON snapshot returned by status and operator pool endpoints.
type PoolStatusV1 struct {
	Version               string               `json:"version"`
	Paused                bool                 `json:"paused"`
	Quiescing             bool                 `json:"quiescing,omitempty"`
	IdleLimitSec            int64                 `json:"idle_limit_sec"`
	EphemeralIdleLimitSec   int64                 `json:"ephemeral_idle_limit_sec"`
	StandardParkedMaxAgeSec int64                 `json:"standard_parked_max_age_sec,omitempty"`
	MaxParkedSlots          int                   `json:"max_parked_slots,omitempty"`
	Dedicated               *DedicatedTelemetryV1 `json:"dedicated,omitempty"`
	PoolCPULimit            float64               `json:"pool_cpu_limit"`
	RAM                   RAMTelemetryV1       `json:"ram"`
	ExecQueueDepth        int                  `json:"exec_queue_depth"`
	Caches                CacheTelemetryV1     `json:"caches"`
	Cleaners              CleanersTelemetryV1  `json:"cleaners"`
	HolderQuotas          map[string]int       `json:"holder_quotas"`
	Slots                 []SlotTelemetryV1    `json:"slots"`
	Projects              []ProjectTelemetryV1 `json:"projects"`
}

// RAMTelemetryV1 reports pool memory budget, live cgroups usage, and MemoryHigh threshold.
type RAMTelemetryV1 struct {
	PoolLimitBytes         int64 `json:"pool_limit_bytes"`
	PoolUsedBytes          int64 `json:"pool_used_bytes"`
	MemoryHighBytes        int64 `json:"memory_high_bytes"`
	AdmittedPeakBytes      int64 `json:"admitted_peak_bytes"`
	DedicatedReservedBytes int64 `json:"dedicated_reserved_bytes,omitempty"`
	DedicatedMaxRAMBytes   int64 `json:"dedicated_max_ram_bytes,omitempty"`
}

// DedicatedTelemetryV1 reports dedicated slot counts, limits, RAM budget, and TTL policy.
type DedicatedTelemetryV1 struct {
	ActiveCount      int   `json:"active_count"`
	TotalCount       int   `json:"total_count"`
	MaxActive        int   `json:"max_active"`
	MaxTotal         int   `json:"max_total"`
	ReservedRAMBytes int64 `json:"reserved_ram_bytes"`
	MaxRAMBytes      int64 `json:"max_ram_bytes"`
	DefaultTTLSec    int64 `json:"default_ttl_sec"`
	MaxTTLSec        int64 `json:"max_ttl_sec"`
}

// CacheTelemetryV1 reports shared cache volume and BuildKit usage vs configured limits.
type CacheTelemetryV1 struct {
	VolumesBytes             int64      `json:"volumes_bytes"`
	VolumesLimitBytes        int64      `json:"volumes_limit_bytes"`
	BuildKitBytes            int64      `json:"buildkit_bytes"`
	BuildKitLimitBytes       int64      `json:"buildkit_limit_bytes"`
	OrphanImagesPrunedLast   int        `json:"orphan_images_pruned_last,omitempty"`
	OrphanVolumesPrunedLast  int        `json:"orphan_volumes_pruned_last,omitempty"`
	OrphanImagesPrunedTotal  int64      `json:"orphan_images_pruned_total,omitempty"`
	OrphanVolumesPrunedTotal int64      `json:"orphan_volumes_pruned_total,omitempty"`
	LastOrphanGCAt           *time.Time `json:"last_orphan_gc_at,omitempty"`
	LastOrphanGCError        string     `json:"last_orphan_gc_error,omitempty"`
}

// CleanerRunStatusV1 reports the latest execution status of a background cleaner.
type CleanerRunStatusV1 struct {
	Running     bool       `json:"running"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	CleanedLast int        `json:"cleaned_last"`
}

// CleanersTelemetryV1 groups Fast and Slow cleaner status snapshots.
type CleanersTelemetryV1 struct {
	Fast CleanerRunStatusV1 `json:"fast"`
	Slow CleanerRunStatusV1 `json:"slow"`
}

// SlotTelemetryV1 reports full telemetry for one live or transitioning slot.
type SlotTelemetryV1 struct {
	SlotID          string            `json:"slot_id"`
	ProjectKey      string            `json:"project_key"`
	ProjectLabel    string            `json:"project_label"`
	RepoRoot        string            `json:"repo_root,omitempty"`
	State           SlotState         `json:"state"`
	Holder          string            `json:"holder,omitempty"`
	SessionSHA256   string            `json:"session_sha256,omitempty"`
	Ephemeral       bool              `json:"ephemeral"`
	SlotClass       SlotClass         `json:"slot_class,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	LastActivityAt  time.Time         `json:"last_activity_at"`
	ParkedAt        *time.Time        `json:"parked_at,omitempty"`
	ExpiresAt       *time.Time        `json:"expires_at,omitempty"`
	LeaseAgeSec     int64             `json:"lease_age_sec"`
	Branch          string            `json:"branch,omitempty"`
	Branches        map[string]string `json:"branches,omitempty"`
	RAMCurrentBytes      int64             `json:"ram_current_bytes"`
	RAMObservedPeakBytes int64             `json:"ram_observed_peak_bytes,omitempty"`
	RAMPeakBytes         int64             `json:"ram_peak_bytes"`
	RAMLimitBytes        int64             `json:"ram_limit_bytes"`
	ForwardPorts    map[string]string `json:"forward_ports,omitempty"`
	AllowedHosts    []string          `json:"allowed_hosts,omitempty"`
	Repos           []RepoStatus      `json:"repos,omitempty"`
}

// ProjectTelemetryV1 summarizes a registered project known to the orchestrator.
type ProjectTelemetryV1 struct {
	ProjectKey      string        `json:"project_key"`
	ProjectLabel    string        `json:"project_label"`
	RepoRoot        string        `json:"repo_root"`
	AuthMode        AuthMode      `json:"auth_mode,omitempty"`
	SecretSource    SecretSource  `json:"secret_source,omitempty"`
	SecretKey       string        `json:"secret_key,omitempty"`
	RAMUnlocked     bool          `json:"ram_unlocked"`
	SigningSource   SigningSource `json:"signing_source,omitempty"`
	SigningKey      string        `json:"signing_key,omitempty"`
	SigningUnlocked bool          `json:"signing_unlocked"`
	ActiveSlots     int           `json:"active_slots"`
	ParkedSlots     int           `json:"parked_slots"`
}

// LogsResponseV1 returns container log output for a slot.
type LogsResponseV1 struct {
	Version string `json:"version"`
	SlotID  string `json:"slot_id"`
	Service string `json:"service,omitempty"`
	Logs    string `json:"logs"`
}

// CachePruneResponseV1 reports cache pruning progress and reclaimed bytes.
type CachePruneResponseV1 struct {
	Version              string `json:"version"`
	Triggered            bool   `json:"triggered"`
	Completed            bool   `json:"completed"`
	ReclaimedBytes       int64  `json:"reclaimed_bytes"`
	OrphanImagesRemoved  int    `json:"orphan_images_removed,omitempty"`
	OrphanVolumesRemoved int    `json:"orphan_volumes_removed,omitempty"`
}

// QuotaResponseV1 returns the active holder quota map.
type QuotaResponseV1 struct {
	Version      string         `json:"version"`
	HolderQuotas map[string]int `json:"holder_quotas"`
}

// QuiesceStatusV1 reports the daemon's in-memory quiesce gate state and drain progress.
type QuiesceStatusV1 struct {
	Version      string     `json:"version,omitempty"`
	Quiesced     bool       `json:"quiesced"`
	Mode         string     `json:"mode,omitempty"`
	InFlightRPCs int        `json:"in_flight_rpcs"`
	ActiveSlots  int        `json:"active_slots,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}