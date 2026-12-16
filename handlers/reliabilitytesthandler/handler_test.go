package reliabilitytesthandler

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DRuggeri/labwatch/watchers/common"
)

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for reliability test")
}

func TestRunLog(t *testing.T) {
	for _, tt := range []struct {
		name        string
		step        string
		failed      bool
		timeout     bool
		wantEntries []string
	}{
		{"success", "done", false, false, []string{`msg="test completed successfully"`, `msg="test iteration succeeded"`, "1 successes | 0 failures", "  done: 1"}},
		{"failure", "booting", true, false, []string{`msg="test failed" step=booting`, `msg="test iteration failed"`, "0 successes | 1 failures", "  booting: 1"}},
		{"timeout", "booting", false, true, []string{`msg="step timed out" step=booting timeout=1`, `msg="test iteration failed"`, "0 successes | 1 failures", "  booting: 1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			path := filepath.Join(t.TempDir(), "reliability.log")
			if err := os.WriteFile(path, []byte("previous run\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var appLog lockedBuffer
			config := &Config{BaseURL: server.URL, LogFile: path, TestInterval: 3600, Timeouts: map[string]int{"booting": 60}}
			if tt.timeout {
				config.Timeouts["booting"] = 1
				config.AbortSteps = []string{"booting"}
			}
			h, err := NewReliabilityTestHandler(config, slog.New(slog.NewTextHandler(&appLog, nil)))
			if err != nil {
				t.Fatal(err)
			}
			if err := h.startTest(false); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool {
				h.statusMutex.RLock()
				defer h.statusMutex.RUnlock()
				return h.currentTestCtx != nil
			})

			var status common.LabStatus
			status.Initializer.CurrentStep = tt.step
			status.Initializer.Failed = tt.failed
			h.processStatusUpdate(status)
			if !tt.timeout {
				if err := h.stopTest(); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, func() bool {
				h.statusMutex.RLock()
				defer h.statusMutex.RUnlock()
				return !h.status.IsRunning
			})

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			log := string(data)
			for _, entry := range append(tt.wantEntries, "previous run\n", `msg="starting new test iteration"`, `msg="step changed"`, "elapsed=", "timeout=", "=== RELIABILITY TEST RESULTS ===", "Total tests run: 1", `msg="reliability test completed"`) {
				if !strings.Contains(log, entry) {
					t.Errorf("log missing %q:\n%s", entry, log)
				}
			}
			if strings.Contains(appLog.String(), "Running totals:") {
				t.Errorf("running totals leaked into application logger: %s", appLog.String())
			}
		})
	}
}

func TestStartTestLogOpenFailure(t *testing.T) {
	var appLog bytes.Buffer
	h, err := NewReliabilityTestHandler(&Config{LogFile: filepath.Join(t.TempDir(), "missing", "test.log")}, slog.New(slog.NewTextHandler(&appLog, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.startTest(false); err == nil {
		t.Fatal("expected log open failure")
	}
	if h.status.IsRunning {
		t.Fatal("test started despite log open failure")
	}
	if !strings.Contains(appLog.String(), "failed to open reliability test log") {
		t.Fatalf("log open error not reported: %s", appLog.String())
	}
}

func TestStopTestStopsLab(t *testing.T) {
	stopRequests := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stoplab" {
			stopRequests <- struct{}{}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := &Config{
		BaseURL:      server.URL,
		LogFile:      filepath.Join(t.TempDir(), "reliability.log"),
		TestInterval: 3600,
	}
	h, err := NewReliabilityTestHandler(config, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.startTest(false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		h.statusMutex.RLock()
		defer h.statusMutex.RUnlock()
		return h.currentTestCtx != nil
	})

	if err := h.stopTest(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopRequests:
	case <-time.After(5 * time.Second):
		t.Fatal("stop test did not request lab shutdown")
	}
	waitFor(t, func() bool {
		h.statusMutex.RLock()
		defer h.statusMutex.RUnlock()
		return !h.status.IsRunning
	})
}

func TestRunTestCancellationDuringPreCommandDoesNotStartLab(t *testing.T) {
	startRequests := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/setlab" {
			startRequests <- struct{}{}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	marker := filepath.Join(t.TempDir(), "pre-command-started")
	h, err := NewReliabilityTestHandler(&Config{
		BaseURL:    server.URL,
		PreCommand: fmt.Sprintf("touch %q; exec sleep 30", marker),
	}, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	testCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- h.runTest(testCtx)
	}()

	waitFor(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runTest returned an error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runTest did not stop after cancellation")
	}
	select {
	case <-startRequests:
		t.Fatal("started lab after test cancellation")
	default:
	}
}

func TestDefaultLogFile(t *testing.T) {
	config := &Config{}
	if _, err := NewReliabilityTestHandler(config, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))); err != nil {
		t.Fatal(err)
	}
	if config.LogFile != "/home/boss/reliability.log" {
		t.Errorf("default log file = %q", config.LogFile)
	}
}

func TestWatchIgnoresUpdatesBetweenIterations(t *testing.T) {
	h, err := NewReliabilityTestHandler(&Config{}, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h.testCtx = context.Background()
	h.currentTestCtx, h.currentTestCancel = context.WithCancel(h.testCtx)
	h.currentTestCancel()
	var status common.LabStatus
	status.Initializer.CurrentStep = "booting"
	updates := make(chan common.LabStatus, 1)
	updates <- status
	close(updates)
	h.Watch(context.Background(), updates)
	if h.status.CurrentStep != "" || len(h.status.CurrentStepTimings) != 0 {
		t.Fatalf("processed status between iterations: %+v", h.status)
	}
}
