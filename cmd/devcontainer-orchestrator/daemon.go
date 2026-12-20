package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/scheduler"
)

// DaemonHandlers bundles subsystem interfaces served over the daemon Unix socket.
type DaemonHandlers struct {
	Lease        contracts.LeaseManager
	Operator     contracts.OperatorService
	SlotFS       contracts.SlotFS
	Project      contracts.ProjectManager
	Auth         contracts.AuthProvider
	Rescue       contracts.RescueManager
	Cache        contracts.CachePruner
	RAM          contracts.RAMScheduler
	ConfigLoader contracts.ConfigLoader
	Validator    contracts.ConfigValidator

	ProjectsRoot string
	StateDir     string
	DockerBin    string
	CgroupBase   string
	CgroupRoot   string

	quiesce rpcQuiesceGate
}

const (
	quiesceModeRPC    = "rpc"
	quiesceModeSlots  = "slots"
	defaultQuiesceTTL = 120 * time.Second
)

type rpcQuiesceGate struct {
	mu          sync.Mutex
	enabled     bool
	mode        string
	expiresAt   time.Time
	inFlight    int
	drainNotify chan struct{}
	timer       *time.Timer
	gen         uint64
}

func isQuiesceControlMethod(method string) bool {
	switch method {
	case contracts.MethodOperatorQuiesce,
		contracts.MethodOperatorPool,
		contracts.MethodStatus,
		contracts.MethodDoctor:
		return true
	default:
		return false
	}
}

func isActiveOrTransitioningSlot(state contracts.SlotState) bool {
	switch state {
	case contracts.SlotStateActive,
		contracts.SlotStateCreating,
		contracts.SlotStateReleasing,
		contracts.SlotStateEvicting:
		return true
	default:
		return false
	}
}

func (g *rpcQuiesceGate) notifyLocked() {
	if g.drainNotify != nil {
		close(g.drainNotify)
		g.drainNotify = nil
	}
}

func (g *rpcQuiesceGate) checkExpiryLocked(now time.Time) {
	if !g.enabled || g.expiresAt.IsZero() || now.Before(g.expiresAt) {
		return
	}
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.enabled = false
	g.mode = ""
	g.expiresAt = time.Time{}
	g.notifyLocked()
}

func (g *rpcQuiesceGate) expire(gen uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gen != gen || !g.enabled {
		return
	}
	g.enabled = false
	g.mode = ""
	g.expiresAt = time.Time{}
	g.timer = nil
	g.notifyLocked()
}

func (g *rpcQuiesceGate) snapshotLocked() contracts.QuiesceStatusV1 {
	st := contracts.QuiesceStatusV1{
		Version:      contracts.OperatorAPIVersion,
		Quiesced:     g.enabled,
		Mode:         g.mode,
		InFlightRPCs: g.inFlight,
	}
	if g.enabled && !g.expiresAt.IsZero() {
		exp := g.expiresAt
		st.ExpiresAt = &exp
	}
	return st
}

func (g *rpcQuiesceGate) snapshot() contracts.QuiesceStatusV1 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.checkExpiryLocked(time.Now())
	return g.snapshotLocked()
}

func (g *rpcQuiesceGate) isActive() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.checkExpiryLocked(time.Now())
	return g.enabled
}

func (g *rpcQuiesceGate) enable(mode string, ttl time.Duration) contracts.QuiesceStatusV1 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.gen++
	gen := g.gen
	g.enabled = true
	g.mode = mode
	g.expiresAt = time.Now().UTC().Add(ttl)
	g.timer = time.AfterFunc(ttl, func() {
		g.expire(gen)
	})
	g.notifyLocked()
	return g.snapshotLocked()
}

func (g *rpcQuiesceGate) disable() contracts.QuiesceStatusV1 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.gen++
	g.enabled = false
	g.mode = ""
	g.expiresAt = time.Time{}
	g.notifyLocked()
	return g.snapshotLocked()
}

func (g *rpcQuiesceGate) enter(method string) (func(), error) {
	if isQuiesceControlMethod(method) {
		return func() {}, nil
	}
	g.mu.Lock()
	g.checkExpiryLocked(time.Now())
	if g.enabled {
		switch g.mode {
		case quiesceModeSlots:
			if method == contracts.MethodAcquire || method == contracts.MethodResume {
				g.mu.Unlock()
				return nil, contracts.NewError(contracts.ErrRestarting, "daemon is quiescing slots for restart")
			}
		default:
			g.mu.Unlock()
			return nil, contracts.NewError(contracts.ErrRestarting, "daemon is quiescing for restart")
		}
	}
	g.inFlight++
	g.mu.Unlock()

	return func() {
		g.mu.Lock()
		if g.inFlight > 0 {
			g.inFlight--
		}
		if g.inFlight == 0 {
			g.notifyLocked()
		}
		g.mu.Unlock()
	}, nil
}

func (g *rpcQuiesceGate) waitInFlight(ctx context.Context) (contracts.QuiesceStatusV1, error) {
	for {
		g.mu.Lock()
		g.checkExpiryLocked(time.Now())
		if g.inFlight == 0 {
			st := g.snapshotLocked()
			g.mu.Unlock()
			return st, nil
		}
		if g.drainNotify == nil {
			g.drainNotify = make(chan struct{})
		}
		ch := g.drainNotify
		g.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return contracts.QuiesceStatusV1{}, contracts.WrapError(contracts.ErrTimeout, "timed out waiting for in-flight RPCs to drain", ctx.Err())
			}
			return contracts.QuiesceStatusV1{}, contracts.WrapError(contracts.ErrCallerCancelled, "quiesce wait cancelled", ctx.Err())
		}
	}
}

func countActiveSlots(ctx context.Context, op contracts.OperatorService) (int, error) {
	if op == nil {
		return 0, nil
	}
	pool, err := op.PoolStatus(ctx, "")
	if err != nil {
		return 0, err
	}
	if pool == nil {
		return 0, nil
	}
	count := 0
	for _, sl := range pool.Slots {
		if isActiveOrTransitioningSlot(sl.State) {
			count++
		}
	}
	return count, nil
}

func handleOperatorQuiesce(ctx context.Context, h *DaemonHandlers, req contracts.OperatorQuiesceRequest) (*contracts.QuiesceStatusV1, error) {
	if !req.Enabled {
		st := h.quiesce.disable()
		return &st, nil
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = quiesceModeRPC
	}
	if mode != quiesceModeRPC && mode != quiesceModeSlots {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid quiesce mode %q (must be rpc or slots)", req.Mode))
	}
	if req.TTLSec < 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec must be >= 0")
	}
	if req.TimeoutSec < 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "timeout_sec must be >= 0")
	}

	ttl := defaultQuiesceTTL
	if req.TTLSec > 0 {
		ttl = time.Duration(req.TTLSec) * time.Second
	}

	st := h.quiesce.enable(mode, ttl)
	if !req.Wait {
		if mode == quiesceModeSlots && h.Operator != nil {
			if count, err := countActiveSlots(ctx, h.Operator); err == nil {
				st.ActiveSlots = count
			}
		}
		return &st, nil
	}

	waitCtx := ctx
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}

	if mode == quiesceModeRPC {
		drained, err := h.quiesce.waitInFlight(waitCtx)
		if err != nil {
			return nil, err
		}
		return &drained, nil
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		count, err := countActiveSlots(waitCtx, h.Operator)
		if err != nil {
			if waitCtx.Err() != nil {
				if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
					return nil, contracts.WrapError(contracts.ErrTimeout, "timed out waiting for active slots to drain", waitCtx.Err())
				}
				return nil, contracts.WrapError(contracts.ErrCallerCancelled, "quiesce wait cancelled", waitCtx.Err())
			}
			return nil, err
		}
		if count == 0 {
			drained := h.quiesce.snapshot()
			drained.ActiveSlots = 0
			return &drained, nil
		}
		select {
		case <-ticker.C:
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return nil, contracts.WrapError(contracts.ErrTimeout, "timed out waiting for active slots to drain", waitCtx.Err())
			}
			return nil, contracts.WrapError(contracts.ErrCallerCancelled, "quiesce wait cancelled", waitCtx.Err())
		}
	}
}

type daemonRuntimeConfig struct {
	ProjectsRoot          string
	StateDir              string
	SocketPath            string
	EngineImage           string
	DockerBin             string
	ExternalNet           string
	CgroupParent          string
	PoolRAMLimitBytes     int64
	PoolCPULimit          float64
	CacheMaxGB            float64
	BuildKitMaxGB         float64
	IdleLimitSec          int64
	EphemeralIdleLimitSec int64
}

func runDaemon(ctx context.Context, args []string) error {
	cfg, err := loadDaemonRuntimeConfig()
	if err != nil {
		return err
	}
	fsFlags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fsFlags.SetOutput(io.Discard)
	fsFlags.StringVar(&cfg.SocketPath, "socket", cfg.SocketPath, "Unix domain socket path")
	fsFlags.StringVar(&cfg.ProjectsRoot, "projects-root", cfg.ProjectsRoot, "projects root directory")
	fsFlags.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "state directory")
	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printFlagUsage(os.Stdout, "Usage: devcontainer-orchestrator daemon [flags]", fsFlags)
			return nil
		}
		return contracts.WrapError(contracts.ErrInvalidArgument, "parse daemon flags", err)
	}

	if err := os.MkdirAll(cfg.ProjectsRoot, 0o755); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create PROJECTS_ROOT", err)
	}
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create STATE_DIR", err)
	}

	handlers, err := buildDaemonHandlers(*cfg)
	if err != nil {
		return err
	}

	if handlers.Lease != nil {
		if err := handlers.Lease.ReconcileStartup(ctx); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "startup reconciliation failed", err)
		}
		if cleaners, ok := handlers.Lease.(interface {
			StartCleaners(context.Context)
			StopCleaners()
		}); ok {
			cleaners.StartCleaners(ctx)
			defer cleaners.StopCleaners()
		}
	}
	discoverProjectCacheVolumes(ctx, handlers)

	var bgWG sync.WaitGroup
	if handlers.Cache != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			ticker := time.NewTicker(15 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					discoverProjectCacheVolumes(ctx, handlers)
					handlers.Cache.TriggerAsync(ctx)
				}
			}
		}()
	}
	if handlers.Rescue != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			ticker := time.NewTicker(1 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, rErr := handlers.Rescue.RunSlowClean(ctx); rErr != nil {
						fmt.Fprintf(os.Stderr, "daemon warning: RunSlowClean: %v\n", rErr)
					}
				}
			}
		}()
	}

	err = serveIPC(ctx, cfg.SocketPath, handlers)
	bgWG.Wait()
	return err
}

func serveIPC(ctx context.Context, socketPath string, handlers *DaemonHandlers) error {
	if socketPath == "" {
		socketPath = operator.DefaultSocketPath
	}
	sockDir := filepath.Dir(socketPath)
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create socket directory", err)
	}
	_ = os.Remove(socketPath)

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("listen unix socket %s", socketPath), err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		return contracts.WrapError(contracts.ErrInternal, "chmod unix socket 0600", err)
	}
	defer func() {
		handlers.quiesce.disable()
		_ = ln.Close()
		_ = os.Remove(socketPath)
	}()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	var connWG sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			continue
		}
		connWG.Add(1)
		go func(c net.Conn) {
			defer connWG.Done()
			handleIPCConn(ctx, c, handlers)
		}(conn)
	}
	connWG.Wait()
	return nil
}

func handleIPCConn(daemonCtx context.Context, conn net.Conn, handlers *DaemonHandlers) {
	defer conn.Close()

	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil && (len(line) == 0 || err != io.EOF) {
		return
	}

	var req contracts.IPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeIPCError(conn, "", contracts.WrapError(contracts.ErrInvalidArgument, "decode IPC request", err))
		return
	}

	reqCtx, cancel := context.WithCancel(daemonCtx)
	defer cancel()

	// Caller Lifeline: cancel reqCtx immediately if client disconnects or closes socket.
	done := make(chan struct{})
	go func() {
		var buf [1]byte
		for {
			_, rErr := reader.Read(buf[:])
			if rErr != nil {
				select {
				case <-done:
				default:
					cancel()
				}
				return
			}
		}
	}()

	payload, callErr := dispatchIPC(reqCtx, daemonCtx, handlers, req)
	close(done)

	if callErr != nil {
		writeIPCError(conn, req.RequestID, callErr)
		return
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		writeIPCError(conn, req.RequestID, contracts.WrapError(contracts.ErrInternal, "marshal IPC response payload", err))
		return
	}
	writeIPCResponse(conn, contracts.IPCResponse{
		OK:        true,
		RequestID: req.RequestID,
		Payload:   raw,
	})
}

func writeIPCError(w io.Writer, reqID string, err error) {
	var ee *contracts.EngineError
	if existing, ok := contracts.AsEngineError(err); ok {
		ee = existing
	} else {
		ee = contracts.WrapError(contracts.ErrInternal, err.Error(), err)
	}
	writeIPCResponse(w, contracts.IPCResponse{
		OK:        false,
		RequestID: reqID,
		Error:     ee,
	})
}

func writeIPCResponse(w io.Writer, resp contracts.IPCResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = w.Write(b)
}

func dispatchIPC(ctx context.Context, daemonCtx context.Context, h *DaemonHandlers, req contracts.IPCRequest) (any, error) {
	leave, err := h.quiesce.enter(req.Method)
	if err != nil {
		return nil, err
	}
	defer leave()

	unmarshal := func(dst any) error {
		if len(req.Payload) == 0 || string(req.Payload) == "null" {
			return nil
		}
		if err := json.Unmarshal(req.Payload, dst); err != nil {
			return contracts.WrapError(contracts.ErrInvalidArgument, "decode request payload", err)
		}
		return nil
	}

	switch req.Method {
	case contracts.MethodAcquire:
		var in contracts.AcquireRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		if h.Cache != nil {
			h.Cache.TriggerAsync(daemonCtx)
		}
		return h.Lease.Acquire(ctx, in)

	case contracts.MethodRelease:
		var in contracts.ReleaseRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		resp, err := h.Lease.Release(ctx, in)
		if err == nil && h.Cache != nil {
			h.Cache.TriggerAsync(daemonCtx)
		}
		return resp, err

	case contracts.MethodPark:
		var in contracts.ParkRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Lease.Park(ctx, in)

	case contracts.MethodResume:
		var in contracts.ResumeRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		if h.Cache != nil {
			h.Cache.TriggerAsync(daemonCtx)
		}
		return h.Lease.Resume(ctx, in)

	case contracts.MethodExec:
		var in contracts.ExecRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Lease.Exec(ctx, in)

	case contracts.MethodFS:
		var in contracts.SlotFSRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		if isMutatingFSOp(in.Op) && in.SlotID != "" && in.SlotID != "@main" {
			if auth, ok := h.Lease.(interface {
				AuthorizeMutation(slotID, sessionID string, operator bool) error
			}); ok {
				if err := auth.AuthorizeMutation(in.SlotID, in.SessionID, in.Operator); err != nil {
					return nil, err
				}
			}
		}
		return h.SlotFS.Execute(ctx, in)

	case contracts.MethodLeaseCheck:
		var in contracts.LeaseCheckRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Project) != "" && h.Project != nil {
			if id, err := resolveProjectIdentity(ctx, h.Project, in.Project); err == nil && id != nil && id.ProjectKey != "" {
				in.Project = id.ProjectKey
			}
		}
		return h.Lease.LeaseCheck(ctx, in)

	case contracts.MethodStatus, contracts.MethodOperatorPool:
		var in contracts.StatusRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		filter := strings.TrimSpace(in.Project)
		if filter != "" && h.Project != nil {
			if id, err := resolveProjectIdentity(ctx, h.Project, filter); err == nil && id != nil && id.ProjectKey != "" {
				filter = id.ProjectKey
			}
		}
		st, err := h.Operator.PoolStatus(ctx, filter)
		if err == nil && st != nil {
			st.Quiescing = h.quiesce.isActive()
		}
		return st, err

	case contracts.MethodOperatorQuiesce:
		var in contracts.OperatorQuiesceRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return handleOperatorQuiesce(ctx, h, in)

	case contracts.MethodOperatorLogs:
		var in contracts.OperatorLogsRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Operator.Logs(ctx, in)

	case contracts.MethodOperatorPause:
		var in contracts.OperatorPauseRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Operator.SetPaused(ctx, in.Paused)

	case contracts.MethodOperatorQuotaGet:
		return h.Operator.GetQuotas(ctx)

	case contracts.MethodOperatorQuotaSet:
		var in contracts.OperatorQuotaRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Operator.SetQuota(ctx, in.HolderPrefix, in.MaxSlots)

	case contracts.MethodOperatorCachePrune:
		var in contracts.OperatorCachePruneRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		discoverProjectCacheVolumes(ctx, h)
		return h.Operator.PruneCaches(ctx, in.Wait)

	case contracts.MethodInit:
		var in contracts.InitRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Project.Init(ctx, in)

	case contracts.MethodProjectCreate:
		var in contracts.ProjectCreateRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Project.Create(ctx, in)

	case contracts.MethodProjectClone:
		var in contracts.ProjectCloneRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		cloner, ok := h.Project.(contracts.ProjectCloner)
		if !ok || cloner == nil {
			return nil, contracts.NewError(contracts.ErrInternal, "project manager does not support project_clone")
		}
		return cloner.Clone(ctx, in)

	case contracts.MethodProjectSync:
		var in contracts.ProjectSyncRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Project.Sync(ctx, in)

	case contracts.MethodSetRemote:
		var in contracts.SetRemoteRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Project.SetRemote(ctx, in)

	case contracts.MethodAuthUnlock:
		var in contracts.AuthUnlockRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		kind := contracts.SecretKind(strings.ToLower(strings.TrimSpace(string(in.Kind))))
		if kind == "" {
			kind = contracts.SecretKindForge
		}
		if kind != contracts.SecretKindForge && kind != contracts.SecretKindSigning {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid kind %q (must be forge or signing)", in.Kind))
		}
		key := strings.TrimSpace(in.Key)
		projectRef := strings.TrimSpace(in.Project)
		if key == "" && projectRef == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "key or project is required for auth-unlock")
		}
		if key != "" && projectRef != "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "specify either key or project for auth-unlock, not both")
		}
		if strings.TrimSpace(in.Token) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "secret on stdin cannot be empty")
		}

		var projectKey, projectLabel string
		resolvedKey := key
		if projectRef != "" {
			id, err := resolveProjectIdentity(ctx, h.Project, projectRef)
			if err != nil {
				return nil, err
			}
			projectKey = id.ProjectKey
			projectLabel = id.ProjectLabel
			resolvedKey = id.ProjectKey
			if h.Auth != nil && id.CanonicalRoot != "" {
				cfg, cfgErr := h.Auth.ResolveAuthConfig(ctx, id.CanonicalRoot, id.ProjectKey)
				if cfgErr != nil {
					if !contracts.IsCode(cfgErr, contracts.ErrIdentityMissing) {
						return nil, cfgErr
					}
				} else if cfg != nil {
					if kind == contracts.SecretKindSigning && cfg.SigningKey != "" {
						resolvedKey = cfg.SigningKey
					} else if kind == contracts.SecretKindForge && cfg.SecretKey != "" {
						resolvedKey = cfg.SecretKey
					}
				}
			}
		}

		if err := h.Auth.UnlockRAM(ctx, kind, resolvedKey, in.Token); err != nil {
			return nil, err
		}
		return &contracts.AuthUnlockResponse{
			Key:          resolvedKey,
			Kind:         kind,
			ProjectKey:   projectKey,
			ProjectLabel: projectLabel,
			UnlockedAt:   time.Now().UTC(),
		}, nil

	case contracts.MethodRescueList:
		var in contracts.RescueListRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		key := strings.TrimSpace(in.Project)
		if key != "" && h.Project != nil {
			if id, err := resolveProjectIdentity(ctx, h.Project, key); err == nil {
				key = id.ProjectKey
			}
		}
		return h.Rescue.List(ctx, key)

	case contracts.MethodRescueInspect:
		var in contracts.RescueInspectRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Rescue.Inspect(ctx, in.ArchiveID)

	case contracts.MethodRescueAnnotate:
		var in contracts.RescueAnnotateRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return h.Rescue.Annotate(ctx, in)

	case contracts.MethodRescuePurge:
		var in contracts.RescuePurgeRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		if err := h.Rescue.Purge(ctx, in); err != nil {
			return nil, err
		}
		return map[string]any{"purged": true, "archive_id": in.ArchiveID}, nil

	case contracts.MethodDoctor:
		var in contracts.DoctorRequest
		if err := unmarshal(&in); err != nil {
			return nil, err
		}
		return runDoctorChecks(ctx, h, in), nil

	default:
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown IPC method %q", req.Method))
	}
}

func isMutatingFSOp(op contracts.FSOperation) bool {
	switch op {
	case contracts.FSOpWrite, contracts.FSOpEdit, contracts.FSOpPut:
		return true
	default:
		return false
	}
}

func resolveProjectIdentity(ctx context.Context, pm contracts.ProjectManager, keyOrLabel string) (*contracts.ProjectIdentity, error) {
	if lookup, ok := pm.(interface {
		LookupByKeyOrLabel(context.Context, string) (*contracts.ProjectIdentity, error)
	}); ok {
		return lookup.LookupByKeyOrLabel(ctx, keyOrLabel)
	}
	return pm.ResolveIdentity(ctx, keyOrLabel)
}

func runDoctorChecks(ctx context.Context, h *DaemonHandlers, req contracts.DoctorRequest) *contracts.DoctorResponse {
	resp := &contracts.DoctorResponse{OK: true}
	add := func(name, status, msg, hint string) {
		if status == "fail" {
			resp.OK = false
		}
		resp.Checks = append(resp.Checks, contracts.DoctorCheck{
			Name:    name,
			Status:  status,
			Message: msg,
			Hint:    hint,
		})
	}

	// 1. Docker socket / CLI connectivity
	dockerBin := h.DockerBin
	if dockerBin == "" {
		dockerBin = "docker"
	}
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		add("docker_socket", "fail", "/var/run/docker.sock is not accessible", "Mount /var/run/docker.sock into the devcontainer-orchestrator container.")
	} else {
		cmd := exec.CommandContext(ctx, dockerBin, "info", "--format", "{{.ServerVersion}}")
		out, err := cmd.CombinedOutput()
		if err != nil {
			add("docker_daemon", "fail", fmt.Sprintf("docker info failed: %v", err), strings.TrimSpace(string(out)))
		} else {
			add("docker_daemon", "ok", "Docker daemon reachable ("+strings.TrimSpace(string(out))+")", "")
		}
	}

	// 2. cgroups v2 visibility & Layer 3 pool cgroup writability
	requireCPU := h.RAM != nil && h.RAM.PoolCPULimit() > 0
	cgStatus, cgMsg, cgHint := scheduler.CheckCgroupV2(h.CgroupBase, h.CgroupRoot, requireCPU)
	add("cgroups_v2", cgStatus, cgMsg, cgHint)

	// 3. Directories
	for _, dir := range []struct {
		name string
		path string
	}{
		{"projects_root", h.ProjectsRoot},
		{"state_dir", h.StateDir},
	} {
		if dir.path == "" {
			continue
		}
		info, err := os.Stat(dir.path)
		if err != nil || !info.IsDir() {
			add(dir.name, "fail", fmt.Sprintf("%s (%s) is missing or not a directory", dir.name, dir.path), "Mount and initialize "+dir.path)
		} else {
			add(dir.name, "ok", fmt.Sprintf("%s accessible (%s)", dir.name, dir.path), "")
		}
	}

	// 4. Project-specific auth, file modes, config validator, and optional --live check
	if strings.TrimSpace(req.Project) != "" && h.Project != nil {
		id, err := resolveProjectIdentity(ctx, h.Project, req.Project)
		if err != nil {
			add("project_identity", "fail", err.Error(), "Verify the project path, owner/repo slug, sticky label, or 8-hex key.")
			return resp
		}
		add("project_identity", "ok", fmt.Sprintf("%s (%s)", id.ProjectLabel, id.ProjectKey), "")

		if h.Auth != nil {
			cfg, aErr := h.Auth.ResolveAuthConfig(ctx, id.CanonicalRoot, id.ProjectKey)
			if aErr != nil {
				hint := "Configure STATE_DIR/profiles.json or optional .devcontainer/agent-devcontainer/agent.env (mode 0600)."
				if ee, ok := contracts.AsEngineError(aErr); ok && ee.Hint != "" {
					hint = ee.Hint
				}
				add("auth_identity", "fail", aErr.Error(), hint)
			} else if cfg != nil {
				ramUnlocked := cfg.SecretSource == contracts.SecretSourceRAM && h.Auth.IsRAMUnlocked(contracts.SecretKindForge, cfg.SecretKey)
				signingUnlocked := cfg.SigningSource == contracts.SigningSourceRAM && h.Auth.IsRAMUnlocked(contracts.SecretKindSigning, cfg.SigningKey)
				add(
					"auth_identity",
					"ok",
					fmt.Sprintf(
						"identity %s <%s>, auth_mode=%s, secret_source=%s, secret_key=%s, ram_unlocked=%v, signing_source=%s, signing_key=%s, signing_unlocked=%v",
						cfg.GitUserName, cfg.GitUserEmail, cfg.AuthMode, cfg.SecretSource, cfg.SecretKey, ramUnlocked, cfg.SigningSource, cfg.SigningKey, signingUnlocked,
					),
					"",
				)
				if cfg.SecretSource == contracts.SecretSourceRAM && !ramUnlocked {
					add("auth_ram", "warn", fmt.Sprintf("RAM forge secret %q is locked", cfg.SecretKey), "Run `devcontainer-orchestrator auth-unlock --key "+cfg.SecretKey+"`.")
				}
				if cfg.SigningSource == contracts.SigningSourceRAM && !signingUnlocked {
					add("signing_ram", "warn", fmt.Sprintf("RAM signing key %q is locked", cfg.SigningKey), "Run `devcontainer-orchestrator auth-unlock --key "+cfg.SigningKey+" --kind signing`.")
				}
			}
		}

		if h.ConfigLoader != nil && h.Validator != nil {
			disc, dErr := h.ConfigLoader.Discover(ctx, id.CanonicalRoot, "")
			if dErr != nil {
				add("config_discovery", "fail", dErr.Error(), "Run devcontainer-orchestrator init --project "+id.CanonicalRoot)
			} else if _, vErr := h.Validator.ValidateStatic(ctx, disc); vErr != nil {
				add("config_validation", "fail", vErr.Error(), "Remove disallowed host mounts, privileged flags, or plaintext secrets.")
			} else {
				add("config_validation", "ok", "static security validation passed", "")
			}
		}

		if req.Live && h.Auth != nil {
			chk, lErr := h.Auth.DoctorLive(ctx, id.CanonicalRoot, id.ProjectKey)
			if lErr != nil {
				add("forge_live", "fail", lErr.Error(), "Unlock pin-vault or verify forge credentials.")
			} else if chk != nil {
				add(chk.Name, chk.Status, chk.Message, chk.Hint)
			}
		}
	}

	return resp
}

func discoverProjectCacheVolumes(ctx context.Context, h *DaemonHandlers) {
	if h == nil || h.Cache == nil || h.ConfigLoader == nil {
		return
	}
	seenRoots := make(map[string]struct{})
	var roots []string
	addRoot := func(r string) {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			return
		}
		if _, ok := seenRoots[trimmed]; ok {
			return
		}
		seenRoots[trimmed] = struct{}{}
		roots = append(roots, trimmed)
	}

	if h.StateDir != "" {
		labelsDir := filepath.Join(h.StateDir, "labels")
		if entries, err := os.ReadDir(labelsDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
					continue
				}
				raw, rErr := os.ReadFile(filepath.Join(labelsDir, ent.Name()))
				if rErr != nil {
					continue
				}
				var claim struct {
					CanonicalRoot string `json:"canonical_root"`
				}
				if json.Unmarshal(raw, &claim) == nil {
					addRoot(claim.CanonicalRoot)
				}
			}
		}
	}

	if h.Operator != nil {
		if pool, err := h.Operator.PoolStatus(ctx, ""); err == nil && pool != nil {
			for _, sl := range pool.Slots {
				addRoot(sl.RepoRoot)
			}
			for _, p := range pool.Projects {
				addRoot(p.RepoRoot)
			}
		}
	}

	var configs []*contracts.DevcontainerConfig
	for _, root := range roots {
		disc, err := h.ConfigLoader.Discover(ctx, root, "")
		if err != nil || disc == nil || disc.Merged == nil {
			continue
		}
		configs = append(configs, disc.Merged)
	}
	_, _ = h.Cache.DiscoverCacheVolumes(ctx, configs)
}
