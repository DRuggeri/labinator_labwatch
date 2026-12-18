package reliabilitytesthandler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DRuggeri/labwatch/watchers/common"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

type Config struct {
	BaseURL      string         `yaml:"baseUrl"`
	TestInterval int            `yaml:"testInterval"` // seconds between tests
	Timeouts     map[string]int `yaml:"timeouts"`     // timeouts per step in seconds
	AbortSteps   []string       `yaml:"abortSteps"`   // steps that cause shutdown on failure/timeout
	PreCommand   string         `yaml:"preCommand"`   // command to execute before each test
	PostCommand  string         `yaml:"postCommand"`  // command to execute after each test
	LogFile      string         `yaml:"logFile"`      // separate reliability test log
}

const defaultLogFile = "/home/boss/reliability.log"

type StepTiming struct {
	StepName  string    `json:"stepName"`
	StartTime time.Time `json:"startTime"`
	EndTime   time.Time `json:"endTime"`
	Duration  float64   `json:"duration"` // in seconds
	TimedOut  bool      `json:"timedOut"`
	Failed    bool      `json:"failed"`
}

type ReliabilityTestStatus struct {
	// Overall statistics
	TotalSuccesses int            `json:"totalSuccesses"`
	TotalFailures  int            `json:"totalFailures"`
	TotalTimeouts  int            `json:"totalTimeouts"`
	TotalTests     int            `json:"totalTests"`
	FailuresByStep map[string]int `json:"failuresByStep"`
	TimeoutsByStep map[string]int `json:"timeoutsByStep"`

	IsRunning          bool         `json:"isRunning"`
	CurrentStep        string       `json:"currentStep"`
	CurrentTestStart   time.Time    `json:"currentTestStart"`
	CurrentStepStart   time.Time    `json:"currentStepStart"`
	CurrentStepTimings []StepTiming `json:"currentStepTimings"`
}

func (s *ReliabilityTestStatus) Clone() ReliabilityTestStatus {
	// Create a deep copy of the status to avoid race conditions during JSON marshaling
	status := ReliabilityTestStatus{
		TotalTests:         s.TotalTests,
		TotalSuccesses:     s.TotalSuccesses,
		TotalFailures:      s.TotalFailures,
		TotalTimeouts:      s.TotalTimeouts,
		IsRunning:          s.IsRunning,
		CurrentStep:        s.CurrentStep,
		CurrentTestStart:   s.CurrentTestStart,
		CurrentStepStart:   s.CurrentStepStart,
		CurrentStepTimings: make([]StepTiming, len(s.CurrentStepTimings)),
		FailuresByStep:     make(map[string]int),
		TimeoutsByStep:     make(map[string]int),
	}
	copy(status.CurrentStepTimings, s.CurrentStepTimings)
	maps.Copy(status.FailuresByStep, s.FailuresByStep)
	maps.Copy(status.TimeoutsByStep, s.TimeoutsByStep)
	return status
}

func NewReliabilityTestStatus() ReliabilityTestStatus {
	return ReliabilityTestStatus{
		FailuresByStep:     make(map[string]int),
		TimeoutsByStep:     make(map[string]int),
		CurrentStepTimings: []StepTiming{},
	}
}

type ReliabilityTestHandler struct {
	log                          *slog.Logger
	runLogMutex                  sync.Mutex
	runLog                       *slog.Logger
	runLogFile                   *os.File
	config                       *Config
	clients                      map[string]chan<- ReliabilityTestStatus
	clientsMutex                 sync.Mutex
	status                       ReliabilityTestStatus
	statusMutex                  sync.RWMutex
	labActionMutex               sync.Mutex
	upgrader                     websocket.Upgrader
	httpClient                   *http.Client
	testCtx                      context.Context    // Overall test lifecycle context
	testCancel                   context.CancelFunc // Cancel function for stopping tests
	currentTestCtx               context.Context    // Context for current test iteration
	currentTestCancel            context.CancelFunc // Cancel function for current test completion
	stepTimeoutCancel            context.CancelFunc // Cancel function for current step timeout
	abortSteps                   map[string]bool
	abortOnAnyFailure            bool // Default from config
	currentTestAbortOnAnyFailure bool // Override for current test run
}

func NewReliabilityTestHandler(config *Config, log *slog.Logger) (*ReliabilityTestHandler, error) {
	if config.LogFile == "" {
		config.LogFile = defaultLogFile
	}
	abortStepsMap := make(map[string]bool)
	abortOnAnyFailure := false

	for _, step := range config.AbortSteps {
		step = strings.TrimSpace(step)
		if step != "" {
			if step == "all" {
				abortOnAnyFailure = true
			} else {
				abortStepsMap[step] = true
			}
		}
	}

	handler := &ReliabilityTestHandler{
		log:                          log.With("component", "reliabilityTestHandler"),
		config:                       config,
		clients:                      make(map[string]chan<- ReliabilityTestStatus),
		httpClient:                   &http.Client{Timeout: 30 * time.Second},
		abortSteps:                   abortStepsMap,
		abortOnAnyFailure:            abortOnAnyFailure,
		currentTestAbortOnAnyFailure: abortOnAnyFailure, // Initialize to default
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
		status: NewReliabilityTestStatus(),
	}

	return handler, nil
}

func (h *ReliabilityTestHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Handle action parameter for starting/stopping tests
	action := r.URL.Query().Get("action")
	if action != "" {
		switch action {
		case "start":
			abortOnFailureOverride := false
			if r.URL.Query().Get("abortOnFailure") == "true" {
				abortOnFailureOverride = true
			}

			if err := h.startTest(abortOnFailureOverride); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("Test started"))
			return
		case "stop":
			if err := h.stopTest(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("Test stopped"))
			return
		default:
			http.Error(w, "Invalid action. Use 'start' or 'stop'", http.StatusBadRequest)
			return
		}
	}

	// Handle non-WebSocket requests (return current status as JSON)
	if r.Header.Get("Upgrade") == "" {
		h.statusMutex.RLock()
		status := h.status.Clone()
		h.statusMutex.RUnlock()

		b, _ := json.Marshal(status)
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
		return
	}

	// Handle WebSocket upgrade
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("websocket upgrade failed", "error", err.Error())
		return
	}
	defer conn.Close()

	// Create channel for this client
	thisChan := make(chan ReliabilityTestStatus, 5) // Buffered to prevent blocking
	clientID := uuid.New().String()

	h.addClient(clientID, thisChan)
	defer h.removeClient(clientID)

	// Send current status immediately
	h.statusMutex.RLock()
	currentStatus := h.status.Clone()
	h.statusMutex.RUnlock()

	if err := conn.WriteJSON(currentStatus); err != nil {
		h.log.Info("failed to send initial status", "error", err.Error())
		return
	}

	// Listen for status updates and send to client
	for {
		select {
		case <-r.Context().Done():
			return
		case status := <-thisChan:
			if err := conn.WriteJSON(status); err != nil {
				h.log.Debug("client disconnected", "error", err.Error())
				return
			}
		}
	}
}

// runLogWriter reports write errors to the application logger, since slog discards them.
type runLogWriter struct {
	file *os.File
	log  *slog.Logger
}

func (w runLogWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if err != nil {
		w.log.Error("failed to write reliability test log", "error", err)
	}
	return n, err
}

func (h *ReliabilityTestHandler) logRun(level slog.Level, message string, args ...any) {
	h.runLogMutex.Lock()
	defer h.runLogMutex.Unlock()
	if h.runLog != nil {
		h.runLog.Log(context.Background(), level, message, args...)
	}
}

// writeRunTotals requires statusMutex to be held.
func (h *ReliabilityTestHandler) writeRunTotals(final bool) {
	h.runLogMutex.Lock()
	defer h.runLogMutex.Unlock()
	if h.runLogFile == nil {
		return
	}
	w := runLogWriter{file: h.runLogFile, log: h.log}
	total, successes := h.status.TotalTests, h.status.TotalSuccesses
	failures := h.status.TotalFailures + h.status.TotalTimeouts
	if !final {
		if total > 0 {
			fmt.Fprintf(w, "Running totals: %d tests completed | %d successes | %d failures | %.1f%% success rate\n",
				total, successes, failures, float64(successes)/float64(total)*100)
		}
		return
	}
	fmt.Fprintf(w, "\n=== RELIABILITY TEST RESULTS ===\nTotal tests run: %d\n\nResults by step:\n", total)
	results := make(map[string]int)
	for step, count := range h.status.FailuresByStep {
		results[step] += count
	}
	for step, count := range h.status.TimeoutsByStep {
		results[step] += count
	}
	if successes > 0 {
		results["done"] += successes
	}
	keys := make([]string, 0, len(results))
	for step := range results {
		keys = append(keys, step)
	}
	sort.Strings(keys)
	for _, step := range keys {
		fmt.Fprintf(w, "  %s: %d\n", step, results[step])
	}
	if total > 0 {
		fmt.Fprintf(w, "\nFinal Results:\n  Successes: %d\n  Failures: %d\n  Success rate: %.2f%% (%d/%d)\n",
			successes, failures, float64(successes)/float64(total)*100, successes, total)
	}
}

// Watch continuously processes status updates from the provided channel
// It always runs to avoid blocking the channel, but only acts on status when a test is running
func (h *ReliabilityTestHandler) Watch(ctx context.Context, statusChan <-chan common.LabStatus) {
	h.log.Debug("starting reliability test status watcher")

	for {
		select {
		case <-ctx.Done():
			return
		case status, ok := <-statusChan:
			if !ok {
				h.log.Error("status channel closed")
				return
			}

			h.statusMutex.RLock()
			testCtx, currentTestCtx := h.testCtx, h.currentTestCtx
			h.statusMutex.RUnlock()

			// Always consume from channel to prevent blocking, but only process if test is running
			if testCtx == nil || testCtx.Err() != nil {
				h.log.Debug("test not running, ignoring status update")
				continue
			}

			// Ignore updates before an iteration starts or after it completes.
			if currentTestCtx == nil || currentTestCtx.Err() != nil {
				h.log.Debug("current test iteration not active, ignoring status update")
				continue
			}

			h.processStatusUpdate(status)
		}
	}
}

func (h *ReliabilityTestHandler) addClient(id string, ch chan<- ReliabilityTestStatus) {
	h.clientsMutex.Lock()
	h.clients[id] = ch
	h.clientsMutex.Unlock()
	h.log.Debug("added reliability test client", "id", id, "totalClients", len(h.clients))
}

func (h *ReliabilityTestHandler) removeClient(id string) {
	h.clientsMutex.Lock()
	delete(h.clients, id)
	clientCount := len(h.clients)
	h.clientsMutex.Unlock()
	h.log.Debug("removed reliability test client", "id", id, "totalClients", clientCount)
}

func (h *ReliabilityTestHandler) broadcastStatus() {
	h.statusMutex.RLock()
	statusCopy := h.status.Clone()
	h.statusMutex.RUnlock()

	h.clientsMutex.Lock()
	if len(h.clients) > 0 {
		h.log.Debug("broadcasting reliability test status", "clients", len(h.clients))

		// Create a copy of clients to avoid holding lock during broadcast
		clientsCopy := make(map[string]chan<- ReliabilityTestStatus, len(h.clients))
		for k, v := range h.clients {
			clientsCopy[k] = v
		}
		h.clientsMutex.Unlock()

		// Broadcast without holding the lock
		for id, ch := range clientsCopy {
			select {
			case ch <- statusCopy:
				// Successfully sent
			default:
				// Channel full, skip this client to avoid blocking
				h.log.Warn("reliability test client channel full, skipping", "id", id)
			}
		}
	} else {
		h.clientsMutex.Unlock()
	}
}

func (h *ReliabilityTestHandler) startTest(abortOnFailureOverride bool) error {
	h.statusMutex.Lock()
	if h.status.IsRunning {
		h.statusMutex.Unlock()
		return fmt.Errorf("reliability test is already running")
	}

	file, err := os.OpenFile(h.config.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		h.statusMutex.Unlock()
		h.log.Error("failed to open reliability test log", "file", h.config.LogFile, "error", err)
		return fmt.Errorf("failed to open reliability test log %q: %w", h.config.LogFile, err)
	}
	h.runLogMutex.Lock()
	h.runLogFile = file
	h.runLog = slog.New(slog.NewTextHandler(runLogWriter{file: file, log: h.log}, nil))
	h.runLogMutex.Unlock()

	h.currentTestAbortOnAnyFailure = abortOnFailureOverride
	h.log.Info("starting reliability test", "abortOnAnyFailure", h.currentTestAbortOnAnyFailure)
	h.logRun(slog.LevelInfo, "starting reliability test", "baseURL", h.config.BaseURL, "testInterval", h.config.TestInterval, "abortOnAnyFailure", h.currentTestAbortOnAnyFailure)

	// Create new context for this test run
	testCtx, testCancel := context.WithCancel(context.Background())
	h.testCtx, h.testCancel = testCtx, testCancel

	h.status = NewReliabilityTestStatus()
	h.status.IsRunning = true
	h.statusMutex.Unlock()

	h.broadcastStatus()

	go func() {
		defer func() {
			h.statusMutex.Lock()
			h.writeRunTotals(true)
			h.logRun(slog.LevelInfo, "reliability test completed")
			h.runLogMutex.Lock()
			if err := h.runLogFile.Close(); err != nil {
				h.log.Error("failed to close reliability test log", "error", err)
			}
			h.runLogFile = nil
			h.runLog = nil
			h.runLogMutex.Unlock()
			h.status.IsRunning = false
			h.statusMutex.Unlock()

			h.broadcastStatus()
			h.log.Info("reliability test stopped")
		}()

		h.logRun(slog.LevelInfo, "starting reliability test loop")
		for {
			select {
			case <-testCtx.Done():
				return
			default:
			}

			err := h.runTest(testCtx)
			if err != nil {
				h.log.Error("test iteration failed", "error", err)
				h.logRun(slog.LevelError, "test iteration failed", "error", err)
				// Wait a bit before retrying
				select {
				case <-testCtx.Done():
					return
				case <-time.After(10 * time.Second):
				}
				continue
			}

			// Wait between tests
			if testCtx.Err() == nil {
				h.statusMutex.RLock()
				total := h.status.TotalTests
				h.statusMutex.RUnlock()
				h.logRun(slog.LevelInfo, "waiting before next test", "totalTests", total)
			}
			select {
			case <-testCtx.Done():
				return
			case <-time.After(time.Duration(h.config.TestInterval) * time.Second):
			}
		}
	}()

	return nil
}

func (h *ReliabilityTestHandler) runTest(testCtx context.Context) error {
	h.statusMutex.Lock()
	h.status.CurrentTestStart = time.Now()
	h.status.CurrentStepTimings = make([]StepTiming, 0)
	h.statusMutex.Unlock()

	h.log.Info("starting new test iteration")
	h.logRun(slog.LevelInfo, "starting new test iteration")

	// Execute pre-command if configured
	if h.config.PreCommand != "" {
		if err := h.executeCommand(testCtx, h.config.PreCommand, "pre-command"); err != nil {
			h.log.Error("pre-command failed", "error", err, "command", h.config.PreCommand)
			h.logRun(slog.LevelError, "pre-command failed", "error", err, "command", h.config.PreCommand)
		}
	}

	if testCtx.Err() != nil {
		return nil
	}

	if err := h.startLab(testCtx); err != nil {
		return fmt.Errorf("failed to start lab: %w", err)
	}

	h.statusMutex.Lock()
	h.currentTestCtx, h.currentTestCancel = context.WithCancel(testCtx)
	currentTestCtx := h.currentTestCtx
	h.statusMutex.Unlock()

	// Wait for test completion or overall test stop
	select {
	case <-testCtx.Done():
		// Overall test run was stopped
		return nil
	case <-currentTestCtx.Done():
		// This individual test iteration completed (success or failure)
		if h.config.PostCommand != "" {
			if err := h.executeCommand(testCtx, h.config.PostCommand, "post-command"); err != nil {
				h.log.Error("post-command failed", "error", err, "command", h.config.PostCommand)
				h.logRun(slog.LevelError, "post-command failed", "error", err, "command", h.config.PostCommand)
			}
		}
		return nil
	}
}

// executeCommand executes a shell command with timeout
func (h *ReliabilityTestHandler) executeCommand(parent context.Context, command, commandType string) error {
	h.log.Debug("executing command", "type", commandType, "command", command)

	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	output, err := cmd.CombinedOutput()

	if err != nil {
		h.log.Error("command execution failed",
			"type", commandType,
			"command", command,
			"error", err,
			"output", string(output))
		return err
	}

	h.log.Debug("command executed successfully",
		"type", commandType,
		"command", command,
		"output", string(output))
	return nil
}

func (h *ReliabilityTestHandler) startLab(ctx context.Context) error {
	h.labActionMutex.Lock()
	defer h.labActionMutex.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	h.log.Debug("starting lab test")

	url := fmt.Sprintf("%s/setlab?lab=virtual-2", h.config.BaseURL)
	resp, err := h.httpClient.Get(url)
	if err != nil {
		return fmt.Errorf("failed to start lab: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	h.log.Debug("lab start request sent successfully")
	return nil
}

func (h *ReliabilityTestHandler) stop() error {
	h.labActionMutex.Lock()
	defer h.labActionMutex.Unlock()

	h.log.Debug("stopping lab test")

	url := fmt.Sprintf("%s/stoplab", h.config.BaseURL)
	resp, err := h.httpClient.Get(url)
	if err != nil {
		return fmt.Errorf("failed to stop lab: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	h.log.Debug("lab stop request sent successfully")
	return nil
}

// processStatusUpdate handles the actual status processing logic
func (h *ReliabilityTestHandler) processStatusUpdate(status common.LabStatus) {
	h.log.Debug("processing status update",
		"currentStep", status.Initializer.CurrentStep,
		"failed", status.Initializer.Failed,
		"labName", status.Initializer.LabName)

	// Check if step changed
	h.statusMutex.Lock()
	if status.Initializer.CurrentStep != h.status.CurrentStep {
		now := time.Now()

		// End previous step timing if exists
		if len(h.status.CurrentStepTimings) > 0 {
			lastTiming := &h.status.CurrentStepTimings[len(h.status.CurrentStepTimings)-1]
			if lastTiming.EndTime.IsZero() {
				lastTiming.EndTime = now
				lastTiming.Duration = lastTiming.EndTime.Sub(lastTiming.StartTime).Seconds()
			}
		}

		// Start new step timing
		lastStep := h.status.CurrentStep
		stepStart := h.status.CurrentStepStart
		if stepStart.IsZero() {
			stepStart = h.status.CurrentTestStart
		}
		timeout := "none"
		if seconds, ok := h.config.Timeouts[status.Initializer.CurrentStep]; ok {
			timeout = fmt.Sprintf("%ds", seconds)
		}
		h.logRun(slog.LevelInfo, "step changed", "from", lastStep, "to", status.Initializer.CurrentStep, "elapsed", now.Sub(stepStart).Round(time.Millisecond), "timeout", timeout)
		h.status.CurrentStep = status.Initializer.CurrentStep
		h.status.CurrentStepStart = now
		h.status.CurrentStepTimings = append(h.status.CurrentStepTimings, StepTiming{
			StepName:  status.Initializer.CurrentStep,
			StartTime: now,
		})

		h.log.Info("step changed", "from", lastStep, "to", status.Initializer.CurrentStep)
		h.statusMutex.Unlock()

		h.setStepTimer(status.Initializer.CurrentStep)
		h.broadcastStatus()
	} else {
		h.statusMutex.Unlock()
	}

	// Check for failure
	if status.Initializer.Failed {
		// Check if we've already processed failure for this test
		if h.currentTestCtx == nil || h.currentTestCtx.Err() != nil {
			h.log.Debug("test failure already processed, ignoring duplicate")
			return
		}
		h.log.Warn("test failed", "step", h.status.CurrentStep)
		h.logRun(slog.LevelWarn, "test failed", "step", h.status.CurrentStep)
		h.handleStepFailure(h.status.CurrentStep, false)
		return
	}

	// Check for completion
	if status.Initializer.CurrentStep == "done" {
		// Check if we've already processed completion for this test
		// (if currentTestCtx is nil or cancelled, test is already completed)
		if h.currentTestCtx == nil || h.currentTestCtx.Err() != nil {
			h.log.Debug("test completion already processed, ignoring duplicate")
			return
		}

		h.log.Info("test completed successfully")
		h.logRun(slog.LevelInfo, "test completed successfully")
		h.statusMutex.Lock()
		h.status.TotalSuccesses++
		h.status.TotalTests++
		h.logRun(slog.LevelInfo, "test iteration succeeded", "duration", fmt.Sprintf("%.1fs", time.Since(h.status.CurrentTestStart).Seconds()))
		h.writeRunTotals(false)

		// End the final step timing
		if len(h.status.CurrentStepTimings) > 0 {
			lastTiming := &h.status.CurrentStepTimings[len(h.status.CurrentStepTimings)-1]
			if lastTiming.EndTime.IsZero() {
				lastTiming.EndTime = time.Now()
				lastTiming.Duration = lastTiming.EndTime.Sub(lastTiming.StartTime).Seconds()
			}
		}
		h.statusMutex.Unlock()

		h.markTestComplete()
	}
}

func (h *ReliabilityTestHandler) setStepTimer(step string) {
	// Cancel existing timeout if any
	if h.stepTimeoutCancel != nil {
		h.stepTimeoutCancel()
	}

	timeout, exists := h.config.Timeouts[step]
	if !exists {
		h.log.Debug("no timeout configured for step", "step", step)
		return
	}

	h.log.Debug("setting timeout for step", "step", step, "timeout", timeout)

	// Use context.WithTimeout for cleaner timeout management
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	h.stepTimeoutCancel = cancel

	// Start timeout goroutine
	go func() {
		<-ctx.Done()
		if ctx.Err() == context.DeadlineExceeded {
			h.log.Warn("step timed out", "step", step, "timeout", timeout)
			h.logRun(slog.LevelWarn, "step timed out", "step", step, "timeout", timeout)
			h.handleStepFailure(step, true)
		}
		// If context was cancelled (not timed out), do nothing
	}()
}

func (h *ReliabilityTestHandler) clearStepTimer() {
	if h.stepTimeoutCancel != nil {
		h.stepTimeoutCancel()
		h.stepTimeoutCancel = nil
	}
}

func (h *ReliabilityTestHandler) handleStepFailure(step string, timedOut bool) {
	h.log.Debug("handling step failure", "step", step, "timedOut", timedOut)

	h.statusMutex.Lock()
	h.status.TotalTests++
	if timedOut {
		h.status.TotalTimeouts++
		h.status.TimeoutsByStep[step]++
	} else {
		h.status.TotalFailures++
		h.status.FailuresByStep[step]++
	}
	h.logRun(slog.LevelWarn, "test iteration failed", "duration", fmt.Sprintf("%.1fs", time.Since(h.status.CurrentTestStart).Seconds()))
	h.writeRunTotals(false)

	// Update current step timing
	if len(h.status.CurrentStepTimings) > 0 {
		lastTiming := &h.status.CurrentStepTimings[len(h.status.CurrentStepTimings)-1]
		if lastTiming.StepName == step && lastTiming.EndTime.IsZero() {
			lastTiming.EndTime = time.Now()
			lastTiming.Duration = lastTiming.EndTime.Sub(lastTiming.StartTime).Seconds()
			lastTiming.TimedOut = timedOut
			lastTiming.Failed = !timedOut
		}
	}

	// Check if this step should trigger abort
	shouldAbort := h.abortSteps[step] || h.currentTestAbortOnAnyFailure
	h.statusMutex.Unlock()

	h.log.Debug("step failure handling", "step", step, "shouldAbort", shouldAbort, "currentTestAbortOnAnyFailure", h.currentTestAbortOnAnyFailure)

	if shouldAbort {
		h.log.Warn("aborting test due to failure on critical step", "step", step, "timedOut", timedOut)
		h.logRun(slog.LevelWarn, "aborting test due to failure on critical step", "step", step, "timedOut", timedOut)
		h.stopTest()
	} else {
		h.markTestComplete()
	}
}

func (h *ReliabilityTestHandler) markTestComplete() {
	h.log.Debug("marking test complete")
	h.clearStepTimer()

	h.statusMutex.Lock()
	h.status.CurrentStep = ""
	h.status.CurrentStepStart = time.Time{}
	h.statusMutex.Unlock()

	h.broadcastStatus()

	// Signal test completion by cancelling the current test context
	if h.currentTestCancel != nil {
		h.log.Debug("cancelling current test context")
		h.currentTestCancel()
		h.currentTestCancel = nil
	} else {
		h.log.Warn("currentTestCancel is nil when trying to mark test complete")
	}
}

func (h *ReliabilityTestHandler) stopTest() error {
	h.statusMutex.Lock()
	testCtx, testCancel := h.testCtx, h.testCancel
	if testCtx == nil || testCtx.Err() != nil {
		h.statusMutex.Unlock()
		return fmt.Errorf("reliability test is not running")
	}
	testCancel()
	h.statusMutex.Unlock()

	h.log.Info("stopping reliability test")
	h.logRun(slog.LevelInfo, "stopping reliability test")
	h.clearStepTimer()

	if err := h.stop(); err != nil {
		h.log.Error("failed to stop lab after stopping reliability test", "error", err)
		return err
	}

	return nil
}
