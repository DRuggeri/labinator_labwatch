package talosinitializer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInitializerDerivesNamesFromScenarioKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "configs.yaml")
	data := []byte("example:\n  nodes:\n    node-one:\n      ip: 192.0.2.1\n      type: virtual\n    hypervisor:\n      ip: 192.0.2.2\n      type: hypervisor\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	initializer, err := NewTalosInitializer(path, dir, "", log)
	if err != nil {
		t.Fatal(err)
	}
	names, err := initializer.GetTalosNodeNames("example")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names["192.0.2.1"] != "node-one" {
		t.Fatalf("unexpected expected names: %v", names)
	}
	_, nodes := initializer.scenarioConfig["example"].GetHypervisorsAndNodes()
	if len(nodes) != 1 || nodes[0].Name != "node-one" {
		t.Fatalf("unexpected nodes: %v", nodes)
	}
}

func TestGroupNodesByHypervisor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "configs.yaml")
	data := []byte(`example:
  nodes:
    vm-one:
      type: virtual
      hypervisor:
        name: host-one
        ip: 192.0.2.99
    vm-two:
      type: virtual
      hypervisor:
        name: host-two
    kvm-one:
      type: hypervisor
      name: kvm-one
      nodename: host-one
      ip: 192.0.2.1
    kvm-two:
      type: hypervisor
      name: kvm-two
      nodename: host-two
      ip: 192.0.2.2
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	initializer, err := NewTalosInitializer(path, dir, "", log)
	if err != nil {
		t.Fatal(err)
	}
	hypervisors, nodes := initializer.scenarioConfig["example"].GetHypervisorsAndNodes()
	grouped, err := groupNodesByHypervisor(hypervisors, nodes)
	if err != nil {
		t.Fatal(err)
	}
	for _, hypervisor := range hypervisors {
		vms := grouped[hypervisor.NodeName]
		want := map[string]string{"host-one": "vm-one", "host-two": "vm-two"}[hypervisor.NodeName]
		if want == "" || len(vms) != 1 || vms[0].Name != want {
			t.Errorf("VMs for %q = %v, want %q", hypervisor.NodeName, vms, want)
		}
	}
	if len(hypervisors) != 2 {
		t.Fatalf("got %d hypervisors, want 2", len(hypervisors))
	}
}

func TestGroupNodesByHypervisorRejectsInvalidReferences(t *testing.T) {
	tests := []struct {
		name        string
		hypervisors []NodeConfig
		nodes       []NodeConfig
	}{
		{"missing nodename", []NodeConfig{{Name: "kvm"}}, nil},
		{"duplicate nodename", []NodeConfig{{NodeName: "host"}, {NodeName: "host"}}, nil},
		{"unknown hypervisor", []NodeConfig{{NodeName: "host"}}, []NodeConfig{{Name: "vm", Type: "virtual", Hypervisor: HypervisorInfo{Name: "other"}}}},
		{"missing hypervisor name", []NodeConfig{{NodeName: "host"}}, []NodeConfig{{Name: "vm", Type: "virtual"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := groupNodesByHypervisor(tt.hypervisors, tt.nodes); err == nil {
				t.Fatal("expected invalid hypervisor configuration error")
			}
		})
	}
}

func TestFinishDiskWipeCancellation(t *testing.T) {
	t.Run("waiting for wipe", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		called := false
		err := finishDiskWipe(ctx, make(chan struct{}), func() error {
			called = true
			return nil
		}, func() bool { return false })
		if !errors.Is(err, context.Canceled) || called {
			t.Fatalf("error = %v, turnOff called = %t", err, called)
		}
	})

	t.Run("waiting for power off", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		close(done)
		err := finishDiskWipe(ctx, done, func() error {
			cancel()
			return nil
		}, func() bool { return false })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context cancellation", err)
		}
	})

	t.Run("power off failure", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		want := errors.New("power off failed")
		err := finishDiskWipe(context.Background(), done, func() error { return want }, func() bool { return false })
		if !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	})

	t.Run("wipe completes", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		called := false
		err := finishDiskWipe(context.Background(), done, func() error {
			called = true
			return nil
		}, func() bool { return true })
		if err != nil || !called {
			t.Fatalf("error = %v, turnOff called = %t", err, called)
		}
	})
}

func TestLocalScriptCommandSuccess(t *testing.T) {
	cmd := localScriptCommand(context.Background(), "sh", "-c", "printf success")
	output, err := runLocalScript(context.Background(), cmd, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || string(output) != "success" {
		t.Fatalf("output = %q, error = %v", output, err)
	}
}

func TestLocalScriptCommandCancelsDescendants(t *testing.T) {
	for _, suffix := range []string{"wait", "exit 0"} {
		t.Run(suffix, func(t *testing.T) {
			testLocalScriptCancellation(t, suffix)
		})
	}
}

func testLocalScriptCancellation(t *testing.T, suffix string) {
	t.Helper()
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	marker := filepath.Join(dir, "marker")
	t.Setenv("READY", ready)
	t.Setenv("MARKER", marker)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := localScriptCommand(ctx, "sh", "-c", `(sleep 1; printf leaked > "$MARKER") & printf ready > "$READY"; `+suffix)
	result := make(chan error, 1)
	go func() {
		_, err := runLocalScript(ctx, cmd, slog.New(slog.NewTextHandler(io.Discard, nil)))
		result <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("script did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("cancelled script unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("script did not stop after cancellation")
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descendant continued after cancellation: stat error = %v", err)
	}
}

type bootstrapLogWriter struct {
	portWait chan struct{}
}

func (w bootstrapLogWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "unable to connect") {
		select {
		case w.portWait <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestBootstrapEtcdCancellationDuringPortWait(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CALLS_FILE\"\n"
	if err := os.WriteFile(filepath.Join(dir, "talosctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CALLS_FILE", calls)

	logWriter := bootstrapLogWriter{portWait: make(chan struct{}, 1)}
	log := slog.New(slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- BootstrapEtcd(ctx, "config", "192.0.2.1", "scenario", "k8s", log)
	}()

	select {
	case <-logWriter.portWait:
	case <-time.After(5 * time.Second):
		t.Fatal("bootstrap did not reach port polling")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bootstrap did not stop after cancellation")
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "kubeconfig") {
		t.Fatal("fetched kubeconfig after cancellation")
	}
}
