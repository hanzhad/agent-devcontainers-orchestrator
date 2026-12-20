package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setTokenRetryTimingsForTest(t *testing.T, initial, maxBackoff, maxElapsed time.Duration) {
	t.Helper()
	origInit := tokenRetryInitialBackoff
	origMax := tokenRetryMaxBackoff
	origElapsed := tokenRetryMaxElapsed
	tokenRetryInitialBackoff = initial
	tokenRetryMaxBackoff = maxBackoff
	tokenRetryMaxElapsed = maxElapsed
	t.Cleanup(func() {
		tokenRetryInitialBackoff = origInit
		tokenRetryMaxBackoff = origMax
		tokenRetryMaxElapsed = origElapsed
	})
}

func TestFetchTokenFromUnixSocket_RetriesTemporaryENOENT(t *testing.T) {
	setTokenRetryTimingsForTest(t, 5*time.Millisecond, 10*time.Millisecond, 2*time.Second)

	dir, err := os.MkdirTemp("", "ado-tok-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, tokenSocketFileName)

	brokerReady := make(chan struct {
		broker *tokenBroker
		err    error
	}, 1)

	go func() {
		time.Sleep(30 * time.Millisecond)
		b, bErr := startTokenBroker(sockPath, "slot-retry", func(_ context.Context, slotID string) (string, error) {
			return "ghp_restarted_" + slotID, nil
		})
		brokerReady <- struct {
			broker *tokenBroker
			err    error
		}{broker: b, err: bErr}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	tok, err := fetchTokenFromUnixSocket(ctx, sockPath)
	elapsed := time.Since(start)

	res := <-brokerReady
	if res.broker != nil {
		defer res.broker.Close()
	}
	if res.err != nil {
		t.Fatalf("startTokenBroker: %v", res.err)
	}
	if err != nil {
		t.Fatalf("fetchTokenFromUnixSocket failed during temporary ENOENT: %v", err)
	}
	if tok != "ghp_restarted_slot-retry" {
		t.Fatalf("fetchTokenFromUnixSocket = %q, want %q", tok, "ghp_restarted_slot-retry")
	}
	if elapsed > time.Second {
		t.Fatalf("token retry took too long: %v", elapsed)
	}
}

func TestFetchTokenFromUnixSocket_CancelAbortsRetry(t *testing.T) {
	setTokenRetryTimingsForTest(t, 5*time.Second, 5*time.Second, 30*time.Second)

	dir, err := os.MkdirTemp("", "ado-tok-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, tokenSocketFileName)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	tok, err := fetchTokenFromUnixSocket(ctx, sockPath)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected cancellation error, got token %q", tok)
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("context cancellation did not abort token retry promptly: elapsed=%v", elapsed)
	}
}
