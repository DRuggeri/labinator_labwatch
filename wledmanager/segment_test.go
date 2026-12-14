package wledmanager

import (
	"bufio"
	"strings"
	"testing"
)

func TestSetSegmentPartialAndIDs(t *testing.T) {
	port := &testPort{reader: strings.NewReader("")}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}
	speed := 0
	if _, err := manager.SetSegment(true, "", &speed, nil, nil, "0", "12"); err != nil {
		t.Fatal(err)
	}
	if got, want := port.writes.String(), "{\"seg\":[{\"id\":0,\"sx\":0},{\"id\":12,\"sx\":0}]}\n"; got != want {
		t.Fatalf("payload = %q, want %q", got, want)
	}
}

func TestSetHeartbeatPreset(t *testing.T) {
	port := &testPort{reader: strings.NewReader("")}
	manager := &WLEDManager{port: port, reader: bufio.NewReader(port)}
	if _, err := manager.SetSegment(true, "heartbeat", nil, nil, nil, "0"); err != nil {
		t.Fatal(err)
	}
	if got, want := port.writes.String(), "{\"seg\":[{\"id\":0,\"fx\":100}]}\n"; got != want {
		t.Fatalf("payload = %q, want %q", got, want)
	}
}
