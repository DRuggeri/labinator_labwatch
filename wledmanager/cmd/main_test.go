package main

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type fakeManager struct {
	response    string
	sendErr     error
	closeErr    error
	setErr      error
	setResponse string
	queries     int
	closed      bool
	effect      string
	speed       *int
	intensity   *int
	colors      [][]int
	segments    []string
}

func (m *fakeManager) Get() (string, error) {
	m.queries++
	return m.response, m.sendErr
}

func (m *fakeManager) SetSegment(_ bool, effect string, speed, intensity *int, colors [][]int, segments ...string) (string, error) {
	m.effect, m.speed, m.intensity, m.colors, m.segments = effect, speed, intensity, colors, segments
	if m.setResponse != "" {
		return m.setResponse, m.setErr
	}
	return `{"success":true}`, m.setErr
}

func (m *fakeManager) Close() error {
	m.closed = true
	return m.closeErr
}

func TestHelp(t *testing.T) {
	for _, args := range [][]string{
		{"-h"}, {"--help"}, {"get", "-h"}, {"set", "--help"}, {"set", "-segment", "1", "-h"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out bytes.Buffer
			err := run(args, &out, func(string, uint) (manager, error) {
				t.Fatal("help opened the serial port")
				return nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, text := range []string{
				"wledmanager get [options]", "wledmanager set [options]",
				"Options must follow the command", "No positional arguments",
				"-port", defaultPort, "-baud", "115200", "-segment",
				"-effect", "-speed", "-intensity", "-colors", "-preset",
				"solid, blink, breathe, heartbeat", "override preset",
			} {
				if !strings.Contains(out.String(), text) {
					t.Errorf("help missing %q:\n%s", text, out.String())
				}
			}
		})
	}
}

func TestOptionPositions(t *testing.T) {
	m := &fakeManager{}
	err := run([]string{"set", "--speed=10", "-segment=1", "--port", "/dev/test", "-baud", "9600", "--"},
		&bytes.Buffer{}, func(port string, baud uint) (manager, error) {
			if port != "/dev/test" || baud != 9600 {
				t.Fatalf("unexpected connection: %q, %d", port, baud)
			}
			return m, nil
		})
	if err != nil || m.speed == nil || *m.speed != 10 || !reflect.DeepEqual(m.segments, []string{"1"}) {
		t.Fatalf("run: error %v, request %+v", err, m)
	}

	for _, args := range [][]string{
		{"--port", "/dev/test", "get"},
		{"get", "extra", "-port", "/dev/test"},
		{"get", "--", "-port", "/dev/test"},
	} {
		err := run(args, &bytes.Buffer{}, func(string, uint) (manager, error) {
			t.Fatalf("opened port for invalid arguments %v", args)
			return nil, nil
		})
		if err == nil {
			t.Fatalf("run(%v) succeeded", args)
		}
	}
}

func TestGet(t *testing.T) {
	const response = `{"state":{"on":true,"seg":[{"id":0,"name":"first"},{"id":12,"name":"last","extra":42}]},"info":{"name":"device"}}`
	tests := []struct {
		args []string
		want string
		err  string
	}{
		{[]string{"get"}, response + "\n", ""},
		{[]string{"get", "-segment", "12"}, `{"id":12,"name":"last","extra":42}` + "\n", ""},
		{[]string{"get", "-segment", "9"}, "", "segment 9 not found"},
	}
	for _, tt := range tests {
		m := &fakeManager{response: response}
		var out bytes.Buffer
		err := run(tt.args, &out, func(port string, baud uint) (manager, error) {
			if port != defaultPort || baud != 115200 {
				t.Fatalf("unexpected connection: %q, %d", port, baud)
			}
			return m, nil
		})
		if (err != nil) != (tt.err != "") || (err != nil && !strings.Contains(err.Error(), tt.err)) {
			t.Fatalf("run(%v): error = %v, want %q", tt.args, err, tt.err)
		}
		if out.String() != tt.want || !m.closed || m.queries != 1 {
			t.Fatalf("run(%v): output %q, closed %v, queries %d", tt.args, out.String(), m.closed, m.queries)
		}
	}
}

func TestSetPresetAndOverrides(t *testing.T) {
	m := &fakeManager{}
	var out bytes.Buffer
	err := run([]string{"set", "-port", "/dev/test", "-baud", "9600", "-segment", "0", "-preset", "blink",
		"-effect", "breathe", "-speed", "0", "-intensity", "1", "-colors", `[[255,170,0],[0,0,0],[64,64,64]]`},
		&out, func(port string, baud uint) (manager, error) {
			if port != "/dev/test" || baud != 9600 {
				t.Fatalf("unexpected connection: %q, %d", port, baud)
			}
			return m, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if m.effect != "breathe" || m.speed == nil || *m.speed != 0 || m.intensity == nil || *m.intensity != 1 ||
		!reflect.DeepEqual(m.colors, [][]int{{255, 170, 0}, {0, 0, 0}, {64, 64, 64}}) ||
		!reflect.DeepEqual(m.segments, []string{"0"}) || m.queries != 0 || !m.closed {
		t.Fatalf("unexpected set request: %+v", m)
	}
}

func TestSetAllUsesDeviceSegments(t *testing.T) {
	m := &fakeManager{response: `{"seg":[{"id":0},{"id":12}]}`}
	err := run([]string{"set", "-speed", "0"}, &bytes.Buffer{}, func(string, uint) (manager, error) { return m, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.segments, []string{"0", "12"}) || m.effect != "" ||
		m.speed == nil || *m.speed != 0 || m.intensity != nil || m.colors != nil || m.queries != 1 {
		t.Fatalf("unexpected set request: %+v", m)
	}
}

func TestSetPresetDefaults(t *testing.T) {
	m := &fakeManager{}
	err := run([]string{"set", "-segment", "1", "-preset", "heartbeat"}, &bytes.Buffer{}, func(string, uint) (manager, error) { return m, nil })
	if err != nil {
		t.Fatal(err)
	}
	if m.effect != "heartbeat" || m.speed == nil || *m.speed != 0 || m.intensity == nil || *m.intensity != 32 ||
		!reflect.DeepEqual(m.colors, [][]int{{255, 0, 0}}) {
		t.Fatalf("unexpected preset request: %+v", m)
	}
}

func TestInvalidArgumentsDoNotOpenPort(t *testing.T) {
	for _, args := range [][]string{
		{}, {"bad"}, {"get", "-speed", "1"}, {"get", "-segment", "-1"},
		{"set", "-segment", "bad", "-speed", "1"},
		{"set", "-preset", "missing"},
		{"set", "-colors", "not-json"},
	} {
		err := run(args, &bytes.Buffer{}, func(string, uint) (manager, error) {
			t.Fatalf("opened port for invalid arguments %v", args)
			return nil, nil
		})
		if err == nil {
			t.Fatalf("run(%v) succeeded", args)
		}
	}
}

func TestSetPassesValuesToWLED(t *testing.T) {
	m := &fakeManager{}
	err := run([]string{"set", "-segment", "1", "-speed", "256", "-intensity", "-1", "-colors", `[[256,2]]`},
		&bytes.Buffer{}, func(string, uint) (manager, error) { return m, nil })
	if err != nil {
		t.Fatal(err)
	}
	if m.speed == nil || *m.speed != 256 || m.intensity == nil || *m.intensity != -1 ||
		!reflect.DeepEqual(m.colors, [][]int{{256, 2}}) {
		t.Fatalf("unexpected set request: %+v", m)
	}
}

func TestDeviceErrors(t *testing.T) {
	for _, m := range []*fakeManager{
		{sendErr: errors.New("read failed")},
		{response: `{"seg":[{}]}`},
		{response: `{"seg":[]}`},
		{response: `{"seg":[{"id":0}]}`, setErr: errors.New("write failed")},
		{response: `{"error":3}`},
		{response: `{"seg":[{"id":0}]}`, setResponse: `{"error":9}`},
		{response: `{"seg":[{"id":0}]}`, closeErr: errors.New("close failed")},
	} {
		err := run([]string{"set", "-effect", "solid"}, &bytes.Buffer{}, func(string, uint) (manager, error) { return m, nil })
		if err == nil || !m.closed {
			t.Fatalf("run() = %v, closed = %v", err, m.closed)
		}
	}
}
