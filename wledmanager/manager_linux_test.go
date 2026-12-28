package wledmanager

import (
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSerialTimeoutKeepsPortUsable(t *testing.T) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("open pseudo-terminal: %v", err)
	}
	master := os.NewFile(uintptr(fd), "ptmx")
	defer master.Close()
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	terminalNumber, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewWLEDManager(fmt.Sprintf("/dev/pts/%d", terminalNumber), 115200, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	if _, err := manager.readLineWithTimeout(50 * time.Millisecond); err == nil {
		t.Fatal("expected a timeout")
	}
	if _, err := master.Write([]byte("response\n")); err != nil {
		t.Fatal(err)
	}
	if response, err := manager.SendCommand(WLEDState{Verbose: true}); err != nil || response != "response\n" {
		t.Fatalf("SendCommand() after timeout = %q, %v", response, err)
	}

	if _, err := master.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	writeResult := make(chan error, 1)
	go func() {
		time.Sleep(650 * time.Millisecond)
		_, err := master.Write([]byte(" response\n"))
		writeResult <- err
	}()
	response, err := manager.SendCommand(WLEDState{Verbose: true})
	if writeErr := <-writeResult; writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil || response != "partial response\n" {
		t.Fatalf("SendCommand() with idle interval = %q, %v", response, err)
	}
}
