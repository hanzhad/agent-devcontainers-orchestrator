package operator

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	defaultRetryInitialBackoff = 200 * time.Millisecond
	defaultRetryMaxBackoff     = 1 * time.Second
	defaultRetryMaxElapsed     = 45 * time.Second
)

// RetryConfig configures transparent exponential-backoff retries across daemon restarts.
type RetryConfig struct {
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	MaxElapsed     time.Duration
}

// DefaultRetryConfig returns the default restart retry timings (200ms initial, 1s max, 45s elapsed).
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		InitialBackoff: defaultRetryInitialBackoff,
		MaxBackoff:     defaultRetryMaxBackoff,
		MaxElapsed:     defaultRetryMaxElapsed,
	}
}

func normalizeRetryConfig(cfg RetryConfig) RetryConfig {
	if cfg.MaxElapsed < 0 {
		return RetryConfig{MaxElapsed: -1}
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultRetryInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultRetryMaxBackoff
	}
	if cfg.MaxBackoff < cfg.InitialBackoff {
		cfg.MaxBackoff = cfg.InitialBackoff
	}
	if cfg.MaxElapsed == 0 {
		cfg.MaxElapsed = defaultRetryMaxElapsed
	}
	return cfg
}

func nextRetryBackoff(current, maxBackoff time.Duration) time.Duration {
	next := current * 2
	if next <= 0 || next > maxBackoff {
		return maxBackoff
	}
	return next
}

func computeRetryDelay(start time.Time, cfg RetryConfig, backoff time.Duration) (time.Duration, bool) {
	if cfg.MaxElapsed < 0 {
		return 0, false
	}
	remaining := cfg.MaxElapsed - time.Since(start)
	if remaining <= 0 {
		return 0, false
	}
	if backoff > remaining {
		return remaining, true
	}
	return backoff, true
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isRetryableDialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return isRetryableDialError(netErr.Err)
	}
	return false
}

func isRetryableBridgeStderr(stderrText string) bool {
	if strings.TrimSpace(stderrText) == "" {
		return false
	}
	lower := strings.ToLower(stderrText)
	patterns := []string{
		"is not running",
		"no such container",
		"is restarting",
		"cannot exec in a stopped state",
		"enoent",
		"no such file or directory",
		"econnrefused",
		"connection refused",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}
