package otelfile

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/DRuggeri/labwatch/watchers/common"
)

var sleepDuration = time.Duration(10) * time.Millisecond
var fileCheckDuration = time.Duration(1) * time.Second
var statUpdateThrottle = time.Duration(100) * time.Millisecond

type OtelFileWatcherConfig struct {
	Path string `yaml:"path"`
}

type OtelFileWatcher struct {
	path             string
	trace            bool
	internalLogChan  chan common.LogEvent
	internalStatChan chan common.LogStats
	stats            *common.LogStats
	statsMutex       sync.RWMutex
	log              *slog.Logger
	currentFile      *os.File
	reader           *bufio.Reader
	lastFileInfo     os.FileInfo
	lineBuffer       []byte
	filters          []*regexp.Regexp
}

func NewOtelFileWatcher(ctx context.Context, path string, trace bool, filters []string, log *slog.Logger) (*OtelFileWatcher, error) {
	if log == nil {
		log = slog.Default()
	}

	compiledFilters := []*regexp.Regexp{}
	for _, f := range filters {
		if r, err := regexp.Compile(f); err != nil {
			return nil, fmt.Errorf("failed to compile filter %q: %w", f, err)
		} else {
			compiledFilters = append(compiledFilters, r)
		}
	}

	return &OtelFileWatcher{
		path:             path,
		trace:            trace,
		internalLogChan:  make(chan common.LogEvent),
		internalStatChan: make(chan common.LogStats),
		log:              log.With("operation", "OtelFileWatcher"),
		stats:            common.NewLogStats(),
		filters:          compiledFilters,
	}, nil
}

func (w *OtelFileWatcher) openFile(tail bool) error {
	if w.currentFile != nil {
		w.currentFile.Close()
		w.currentFile = nil
		w.reader = nil
	}

	file, err := os.Open(w.path)
	if err != nil {
		return fmt.Errorf("failed to open file %s: %w", w.path, err)
	}

	// Get file info for rotation detection
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return fmt.Errorf("failed to stat file %s: %w", w.path, err)
	}

	w.currentFile = file
	w.lastFileInfo = info
	w.reader = bufio.NewReader(file)
	w.lineBuffer = make([]byte, 0, 4096) // Initialize line buffer

	// Seek to end of file to start tailing on first start - otherwise, read the whole file
	if tail {
		w.currentFile.Seek(0, 2)
		// Reset reader after seek
		w.reader = bufio.NewReader(w.currentFile)
	}

	w.log.Debug("opened file for tailing", "path", w.path, "size", info.Size(), "tail", tail)
	return nil
}

// readLine reads a complete line from the file, handling EOF gracefully for tailing
func (w *OtelFileWatcher) readLine() (string, error) {
	if w.reader == nil {
		return "", fmt.Errorf("reader not initialized")
	}

	for {
		line, err := w.reader.ReadString('\n')
		if err == io.EOF && line != "" {
			// We got some data but hit EOF - save it for next time and return empty for now
			// This handles the case where a line is being written while we're reading
			return "", io.EOF
		}
		if err == io.EOF {
			// No data and EOF - this is normal for tailing, just return EOF
			return "", io.EOF
		}
		if err != nil {
			// Some other error
			return "", err
		}

		// Remove the newline character and return the line
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r") // Handle Windows line endings too

		// Apply filters
		if len(w.filters) > 0 {
			for _, f := range w.filters {
				if f.MatchString(line) {
					return "", nil
				}
			}
		}

		if line != "" {
			return line, nil
		}
		// Empty line, continue reading
	}
}

func (w *OtelFileWatcher) checkFileRotation() bool {
	// Check if the file path still points to the same file
	info, err := os.Stat(w.path)
	if err != nil {
		w.log.Warn("failed to stat file for rotation check", "path", w.path, "error", err)
		return true // Assume rotation if we can't stat
	}

	// Compare file identity (different ways on different systems)
	if w.lastFileInfo == nil {
		return true
	}

	// Check inode (platform-specific implementation)
	if w.checkInodeRotation(info, w.lastFileInfo) {
		return true
	}

	// Check if size decreased (strong indicator of rotation)
	if info.Size() < w.lastFileInfo.Size() {
		w.log.Debug("file rotation detected - size decreased",
			"path", w.path,
			"oldSize", w.lastFileInfo.Size(),
			"newSize", info.Size())
		return true
	}

	// Check if modification time is significantly different
	if info.ModTime().Before(w.lastFileInfo.ModTime()) {
		w.log.Debug("file rotation detected - modification time went backwards",
			"path", w.path,
			"oldModTime", w.lastFileInfo.ModTime(),
			"newModTime", info.ModTime())
		return true
	}

	return false
}

func (w *OtelFileWatcher) Watch(controlContext context.Context, eventChan chan<- common.LogEvent, statChan chan<- common.LogStats) {
	// File reading goroutine
	go func() {
		lastFileCheck := time.Now()

		for {
			select {
			case <-controlContext.Done():
				return
			default:
				// Not ready to read from control channel - carry on
			}

			// Check if we need to open/reopen the file
			if w.currentFile == nil {
				if err := w.openFile(true); err != nil {
					w.log.Error("failed to open file", "error", err)
					time.Sleep(sleepDuration)
					continue
				}
				lastFileCheck = time.Now()
			} else if time.Since(lastFileCheck) > fileCheckDuration {
				if w.checkFileRotation() {
					w.log.Debug("reopening file due to rotation")
					w.openFile(false)
				}
				lastFileCheck = time.Now()
			}

			// Try to read a line
			line, err := w.readLine()
			if err == io.EOF {
				// Reached EOF - normal for tailing, just sleep and try again
				if w.trace {
					w.log.Debug("reached EOF, waiting for new data")
				}
				time.Sleep(sleepDuration)
				continue
			} else if err != nil {
				w.log.Error("read error", "error", err)
				// Force file reopen on next iteration
				if w.currentFile != nil {
					w.currentFile.Close()
					w.currentFile = nil
					w.reader = nil
				}
				time.Sleep(sleepDuration)
				continue
			}

			if line != "" {
				w.log.Debug("read line", "length", len(line))
				events, stats := w.normalizeEvents([]byte(line))
				w.log.Debug("normalized events", "count", len(events))

				if len(events) > 0 {
					for _, e := range events {
						w.internalLogChan <- e
					}
					w.updateStats(stats)

					// Create a deep copy of stats before sending to avoid concurrent access
					statsCopy := w.getStatsCopy()
					w.internalStatChan <- statsCopy
				}
			}
		}
	}()

	// Event forwarding loop
	var lastStatusUpdate time.Time
	var pendingStats *common.LogStats
	var statsTimer *time.Timer
	var statsTimerC <-chan time.Time
	scheduleStats := func(delay time.Duration) {
		if statsTimerC == nil {
			statsTimer = time.NewTimer(delay)
			statsTimerC = statsTimer.C
		}
	}
	flushStats := func() {
		if pendingStats == nil {
			return
		}
		if delay := time.Until(lastStatusUpdate.Add(statUpdateThrottle)); delay > 0 {
			scheduleStats(delay)
			return
		}
		select {
		case statChan <- *pendingStats:
			lastStatusUpdate = time.Now()
			pendingStats = nil
		default:
			w.log.Warn("stats channel full, retrying latest stats")
			scheduleStats(statUpdateThrottle)
		}
	}
	droppedEvents := 0
	dropWarnTime := time.Now()
	for {
		select {
		case <-controlContext.Done():
			if statsTimer != nil {
				statsTimer.Stop()
			}
			if w.currentFile != nil {
				w.currentFile.Close()
			}
			return
		case event := <-w.internalLogChan:
			// Drain all available events to avoid blocking the file reader
			events := []common.LogEvent{event}
		DrainEvents:
			for {
				select {
				case additionalEvent := <-w.internalLogChan:
					events = append(events, additionalEvent)
				default:
					break DrainEvents
				}
			}

			// Forward all events
			for _, e := range events {
				select {
				case eventChan <- e:
					if w.trace {
						w.log.Debug("forwarded event to main channel")
					}
				default:
					droppedEvents++
					dropWarnTime = time.Now().Add(time.Second)
				}
			}

			if droppedEvents > 0 && time.Now().After(dropWarnTime) {
				w.log.Warn("event channel was full, dropped events", "count", droppedEvents)
				droppedEvents = 0
			}
		case stats := <-w.internalStatChan:
			pendingStats = &stats
			flushStats()
		case <-statsTimerC:
			statsTimerC = nil
			flushStats()
		}
	}
}

func (w *OtelFileWatcher) updateStats(stats common.LogStats) {
	w.statsMutex.Lock()
	defer w.statsMutex.Unlock()

	w.stats.Add(stats)
}

// getStatsCopy creates a deep copy of LogStats for safe JSON marshaling
func (w *OtelFileWatcher) getStatsCopy() common.LogStats {
	w.statsMutex.RLock()
	defer w.statsMutex.RUnlock()

	return w.stats.Clone()
}
