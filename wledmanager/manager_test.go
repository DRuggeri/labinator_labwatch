package wledmanager

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type testPort struct {
	reader io.Reader
	writes bytes.Buffer
	closed bool
	short  bool
}

func (port *testPort) Read(buffer []byte) (int, error) {
	return port.reader.Read(buffer)
}

func (port *testPort) Write(buffer []byte) (int, error) {
	if port.short {
		return 0, nil
	}
	return port.writes.Write(buffer)
}

func (port *testPort) Close() error {
	port.closed = true
	return nil
}

func TestSendCommandReusesPortAndReader(t *testing.T) {
	port := &testPort{reader: strings.NewReader("first\nsecond\n")}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}

	for _, expected := range []string{"first\n", "second\n"} {
		response, err := manager.SendCommand(WLEDState{Verbose: true})
		if err != nil || response != expected {
			t.Fatalf("SendCommand() = %q, %v; want %q", response, err, expected)
		}
	}
	if got := port.writes.String(); got != "{\"v\":true}\n{\"v\":true}\n" {
		t.Fatalf("writes = %q", got)
	}
	if port.closed {
		t.Fatal("port closed before Close")
	}
	if err := manager.Close(); err != nil || !port.closed {
		t.Fatalf("Close() = %v, closed = %v", err, port.closed)
	}
}

func TestSendCommandWithoutResponse(t *testing.T) {
	port := &testPort{reader: strings.NewReader("")}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}
	response, err := manager.SendCommand(WLEDState{On: boolPtr(true)})
	if err != nil || response != "" || port.writes.String() != "{\"on\":true}\n" {
		t.Fatalf("SendCommand() = %q, %v; writes = %q", response, err, port.writes.String())
	}
}

func TestGet(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		port := &testPort{reader: strings.NewReader("{\"state\":{\"on\":true}}\n")}
		manager := &WLEDManager{port: port, reader: bufio.NewReader(port), verbose: verbose}
		response, err := manager.Get()
		if err != nil || response != "{\"state\":{\"on\":true}}\n" || port.writes.String() != "{\"v\":true}\n" {
			t.Fatalf("Get() with verbose=%v: response = %q, error = %v, writes = %q", verbose, response, err, port.writes.String())
		}
		if manager.verbose != verbose {
			t.Fatalf("Get() changed verbose setting from %v", verbose)
		}
	}
}

func TestGetWriteError(t *testing.T) {
	port := &testPort{reader: strings.NewReader(""), short: true}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}
	if _, err := manager.Get(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Get() error = %v; want short write", err)
	}
}

func TestSendCommandShortWrite(t *testing.T) {
	port := &testPort{reader: strings.NewReader(""), short: true}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}
	if _, err := manager.SendCommand(WLEDState{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("SendCommand() error = %v; want short write", err)
	}
}

func TestNewWLEDManagerInvalidPort(t *testing.T) {
	if manager, err := NewWLEDManager("/nonexistent/wled-serial-port", 115200, true, nil); err == nil {
		manager.Close()
		t.Fatal("expected an error opening an invalid port")
	}
}

func TestReadTimeoutKeepsPortOpen(t *testing.T) {
	port := &testPort{reader: strings.NewReader("")}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}
	if _, err := manager.readLineWithTimeout(time.Millisecond); err == nil {
		t.Fatal("expected a timeout")
	}
	if port.closed {
		t.Fatal("port closed on timeout")
	}
	port.reader = strings.NewReader("response\n")
	if response, err := manager.SendCommand(WLEDState{Verbose: true}); err != nil || response != "response\n" {
		t.Fatalf("SendCommand() after timeout = %q, %v", response, err)
	}
}
