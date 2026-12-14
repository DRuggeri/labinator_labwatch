package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DRuggeri/labwatch/watchers/common"
	"github.com/gorilla/websocket"
)

func TestRunTestOutcomes(t *testing.T) {
	tests := []struct {
		name        string
		step        string
		failed      bool
		timeout     bool
		abort       bool
		closeEarly  bool
		wantOutcome iterationOutcome
		wantError   bool
		wantSuccess int
		wantFailure int
	}{
		{name: "success", step: "done", wantOutcome: iterationSucceeded, wantSuccess: 1},
		{name: "step failure", step: "starting", failed: true, wantOutcome: iterationFailed, wantFailure: 1},
		{name: "timeout", step: "starting", timeout: true, wantOutcome: iterationFailed, wantFailure: 1},
		{name: "critical timeout", step: "starting", timeout: true, abort: true, wantOutcome: iterationFailed, wantFailure: 1},
		{name: "closed before completion", closeEarly: true, wantOutcome: iterationInterrupted, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mux := http.NewServeMux()
			mux.HandleFunc("/setlab", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("Upgrade: %v", err)
					return
				}
				defer conn.Close()
				if tt.closeEarly {
					if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
						t.Errorf("Write close message: %v", err)
					}
					return
				}
				var status common.LabStatus
				status.Initializer.CurrentStep = tt.step
				status.Initializer.Failed = tt.failed
				if err := conn.WriteJSON(status); err != nil {
					t.Errorf("Write status: %v", err)
					return
				}
				conn.ReadMessage()
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			config := &Config{BaseURL: server.URL, Timeouts: map[string]int{}}
			if tt.timeout {
				config.Timeouts[tt.step] = 1
			}
			if tt.abort {
				config.AbortSteps = []string{tt.step}
			}
			var logs bytes.Buffer
			rt := NewReliabilityTest(config, slog.New(slog.NewTextHandler(&logs, nil)))
			if tt.abort {
				rt.Run()
				if !strings.Contains(logs.String(), "test iteration failed") || strings.Contains(logs.String(), "test iteration succeeded") {
					t.Errorf("unexpected iteration logs: %s", logs.String())
				}
				if rt.successCount != 0 || rt.failureCount != 1 || rt.totalTests != 1 || rt.testResults[tt.step] != 1 || !rt.shutdownRequested.Load() {
					t.Errorf("unexpected critical timeout results: successes=%d failures=%d total=%d step=%d shutdown=%t",
						rt.successCount, rt.failureCount, rt.totalTests, rt.testResults[tt.step], rt.shutdownRequested.Load())
				}
				return
			}
			_, outcome, err := rt.runTest()
			if (err != nil) != tt.wantError {
				t.Fatalf("runTest error = %v, want error %t", err, tt.wantError)
			}
			if outcome != tt.wantOutcome {
				t.Errorf("outcome = %v, want %v", outcome, tt.wantOutcome)
			}
			if rt.successCount != tt.wantSuccess || rt.failureCount != tt.wantFailure || rt.totalTests != tt.wantSuccess+tt.wantFailure {
				t.Errorf("counts = (%d successes, %d failures, %d total), want (%d, %d, %d)",
					rt.successCount, rt.failureCount, rt.totalTests, tt.wantSuccess, tt.wantFailure, tt.wantSuccess+tt.wantFailure)
			}
			if tt.wantSuccess+tt.wantFailure > 0 && rt.testResults[tt.step] != 1 {
				t.Errorf("result for step %q = %d, want 1", tt.step, rt.testResults[tt.step])
			}
			if rt.shutdownRequested.Load() != tt.abort {
				t.Errorf("shutdown requested = %t, want %t", rt.shutdownRequested.Load(), tt.abort)
			}
		})
	}
}
