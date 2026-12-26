package gateway

import (
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	activityFileName                    = "last_activity"
	defaultActivityThrottle             = 5 * time.Second
	defaultActivityByteThreshold  int64 = 4096
	defaultActivityByteWindow           = 10 * time.Second
)

// activityTracker persists throttled UnixNano timestamps of allowed gateway traffic.
type activityTracker struct {
	mu            sync.Mutex
	filePath      string
	throttleNs    int64
	byteWindowNs  int64
	byteThreshold int64
	lastWritten   int64
	windowStart   int64
	windowBytes   int64
}

func newActivityTracker(filePath string, throttle, byteWindow time.Duration, byteThreshold int64) *activityTracker {
	cleanPath := strings.TrimSpace(filePath)
	if cleanPath == "" {
		return nil
	}
	if throttle <= 0 {
		throttle = defaultActivityThrottle
	}
	if byteWindow <= 0 {
		byteWindow = defaultActivityByteWindow
	}
	if byteThreshold <= 0 {
		byteThreshold = defaultActivityByteThreshold
	}
	return &activityTracker{
		filePath:      cleanPath,
		throttleNs:    throttle.Nanoseconds(),
		byteWindowNs:  byteWindow.Nanoseconds(),
		byteThreshold: byteThreshold,
	}
}

// RecordRequest records an allowed HTTP, CONNECT, Git, or TCP forward request.
func (t *activityTracker) RecordRequest() {
	if t == nil {
		return
	}
	now := time.Now().UTC().UnixNano()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastWritten == 0 || now-t.lastWritten >= t.throttleNs {
		t.writeTimestampLocked(now)
	}
}

// RecordBytes accumulates tunnel bytes in a tumbling window and records activity
// only when the window reaches byteThreshold, preventing tiny keepalives from resetting TTL.
func (t *activityTracker) RecordBytes(n int64) {
	if t == nil || n <= 0 {
		return
	}
	now := time.Now().UTC().UnixNano()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.windowStart == 0 || now-t.windowStart >= t.byteWindowNs {
		t.windowStart = now
		t.windowBytes = 0
	}
	t.windowBytes += n
	if t.windowBytes >= t.byteThreshold {
		t.windowBytes = 0
		t.windowStart = now
		if t.lastWritten == 0 || now-t.lastWritten >= t.throttleNs {
			t.writeTimestampLocked(now)
		}
	}
}

func (t *activityTracker) writeTimestampLocked(nowNs int64) {
	data := []byte(strconv.FormatInt(nowNs, 10))
	tmp := t.filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		if err := os.Rename(tmp, t.filePath); err == nil {
			t.lastWritten = nowNs
			return
		}
		_ = os.Remove(tmp)
	}
	if err := os.WriteFile(t.filePath, data, 0o644); err == nil {
		t.lastWritten = nowNs
	}
}

type activityWriter struct {
	dst     io.Writer
	tracker *activityTracker
}

func (w *activityWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 && w.tracker != nil {
		w.tracker.RecordBytes(int64(n))
	}
	return n, err
}
