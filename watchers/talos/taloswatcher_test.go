package talos

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	cosiapi "github.com/cosi-project/runtime/api/v1alpha1"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	cosiserver "github.com/cosi-project/runtime/pkg/state/protobuf/server"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	tclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"
)

func TestNewTalosWatcherRequiresExpectedNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "talosconfig")
	if err := os.WriteFile(path, []byte("context: lab\ncontexts:\n  lab:\n    nodes: [192.0.2.1, 192.0.2.2]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, names := range []map[string]string{
		nil,
		{"192.0.2.1": "one"},
		{"192.0.2.1": "one", "192.0.2.2": "two", "192.0.2.3": "extra"},
	} {
		if _, err := NewTalosWatcher(context.Background(), path, "lab", names, log); err == nil {
			t.Fatalf("accepted invalid expected names: %v", names)
		}
	}
	names := map[string]string{"192.0.2.1": "one", "192.0.2.2": "two"}
	if _, err := NewTalosWatcher(context.Background(), path, "lab", names, log); err != nil {
		t.Fatal(err)
	}
}

func TestMachineStatusWatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	source := inmem.NewState()
	initial := talosruntime.NewMachineStatus()
	initial.TypedSpec().Stage = talosruntime.MachineStageBooting
	initial.TypedSpec().Status.UnmetConditions = []talosruntime.UnmetCondition{{Name: "services"}}
	if err := source.Create(ctx, initial); err != nil {
		t.Fatal(err)
	}

	startWatch := func() (chan NodeStatus, context.CancelFunc, chan error) {
		t.Helper()
		watchCtx, stop := context.WithCancel(ctx)
		updates := make(chan NodeStatus, 4)
		done := make(chan error, 1)
		go func() {
			done <- watchMachineStatus(watchCtx, "node", source, func(machineStatus *talosruntime.MachineStatus) {
				status := NodeStatus{}
				applyMachineStatus(&status, machineStatus)
				updates <- status
			})
		}()
		return updates, stop, done
	}
	next := func(updates <-chan NodeStatus) NodeStatus {
		t.Helper()
		select {
		case update := <-updates:
			return update
		case <-ctx.Done():
			t.Fatal("timed out waiting for machine status")
			return NodeStatus{}
		}
	}
	stopWatch := func(stop context.CancelFunc, done <-chan error) {
		t.Helper()
		stop()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("watch returned %v, want cancellation", err)
			}
		case <-ctx.Done():
			t.Fatal("watch did not stop")
		}
	}

	updates, stop, done := startWatch()
	got := next(updates)
	if got.Stage != "BOOTING" || got.Ready || len(got.UnmetConditions) != 1 || got.UnmetConditions[0] != "services" {
		t.Fatalf("initial status = %+v", got)
	}

	resource, err := source.Get(ctx, initial.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	updated := resource.(*talosruntime.MachineStatus)
	updated.TypedSpec().Stage = talosruntime.MachineStageRunning
	updated.TypedSpec().Status.Ready = true
	updated.TypedSpec().Status.UnmetConditions = nil
	if err := source.Update(ctx, updated); err != nil {
		t.Fatal(err)
	}
	got = next(updates)
	if got.Stage != "RUNNING" || !got.Ready || len(got.UnmetConditions) != 0 {
		t.Fatalf("updated status = %+v", got)
	}
	stopWatch(stop, done)

	updates, stop, done = startWatch()
	got = next(updates)
	if got.Stage != "RUNNING" || !got.Ready {
		t.Fatalf("reconnected status = %+v", got)
	}
	if err := source.Destroy(ctx, initial.Metadata()); err != nil {
		t.Fatal(err)
	}
	got = next(updates)
	if got.Stage != "unknown" || got.Ready || len(got.UnmetConditions) != 0 {
		t.Fatalf("destroyed status = %+v", got)
	}
	stopWatch(stop, done)
}

type testMachineService struct {
	machine.UnimplementedMachineServiceServer
	phases <-chan string
}

func (service testMachineService) Events(_ *machine.EventsRequest, stream grpc.ServerStreamingServer[machine.Event]) error {
	send := func(name string) error {
		payload, err := anypb.New(&machine.PhaseEvent{Phase: name, Action: machine.PhaseEvent_START})
		if err != nil {
			return err
		}
		payload.TypeUrl = "talos/runtime/machine.PhaseEvent"
		return stream.Send(&machine.Event{Data: payload})
	}
	for _, name := range []string{"first", "second"} {
		if err := send(name); err != nil {
			return err
		}
	}
	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case name := <-service.phases:
			if err := send(name); err != nil {
				return err
			}
		}
	}
}

func TestNodeWatcherReconnectsMachineStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	source := inmem.NewState()
	initial := talosruntime.NewMachineStatus()
	initial.TypedSpec().Stage = talosruntime.MachineStageBooting
	initial.TypedSpec().Status.UnmetConditions = []talosruntime.UnmetCondition{{Name: "services", Reason: "initial"}}
	if err := source.Create(ctx, initial); err != nil {
		t.Fatal(err)
	}

	phases := make(chan string)
	install := talosruntime.NewUnattendedInstallStatus()
	install.TypedSpec().Phase = talosruntime.UnattendedInstallPhaseWaitingForReboot
	if err := source.Create(ctx, install); err != nil {
		t.Fatal(err)
	}
	newConfig := func(hostname string) *configresource.MachineConfig {
		t.Helper()
		provider, err := configloader.NewFromBytes([]byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: " + hostname + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		return configresource.NewMachineConfig(provider)
	}
	config := newConfig("node")
	if err := source.Create(ctx, config); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "talos.sock")
	startServer := func() *grpc.Server {
		t.Helper()
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		server := grpc.NewServer()
		cosiapi.RegisterStateServer(server, cosiserver.NewState(source))
		machine.RegisterMachineServiceServer(server, testMachineService{phases: phases})
		go server.Serve(listener)
		t.Cleanup(server.Stop)
		return server
	}
	server := startServer()

	watcher := NodeWatcher{
		expectedName: "node",
		CurrentStatus: NodeStatus{
			Node: "node", WatcherState: CONNECTION_DISCONNECTED, Stage: "unknown",
			Phase: map[string]string{}, Tasks: map[string]string{},
			Services: map[string]ServiceStatus{}, Sequences: map[string]string{},
		},
		configOpts: []tclient.OptionFunc{
			tclient.WithEndpoints("node"), tclient.WithUnixSocket(socket),
			tclient.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
		},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	updates := make(chan NodeStatus, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watcher.Watch(ctx, updates)
	}()
	await := func(want ConnectionState, stage TalosStage, phase string, installed bool) {
		t.Helper()
		for {
			select {
			case got := <-updates:
				if got.WatcherState == want && got.Stage == stage && got.Installed == installed && (phase == "" || got.Phase[phase] == "START") {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for state %s, stage %s, phase %s, installed %t", want, stage, phase, installed)
			}
		}
	}

	await(CONNECTION_OK, "BOOTING", "second", false)
	setInstallPhase := func(phase talosruntime.UnattendedInstallPhase) {
		t.Helper()
		current, err := source.Get(ctx, install.Metadata())
		if err != nil {
			t.Fatal(err)
		}
		current.(*talosruntime.UnattendedInstallStatus).TypedSpec().Phase = phase
		if err := source.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	setInstallPhase(talosruntime.UnattendedInstallPhaseInstalled)
	await(CONNECTION_OK, "BOOTING", "second", true)
	setInstallPhase(talosruntime.UnattendedInstallPhaseWaitingForReboot)
	await(CONNECTION_OK, "BOOTING", "second", false)
	setInstallPhase(talosruntime.UnattendedInstallPhaseInstalled)
	await(CONNECTION_OK, "BOOTING", "second", true)
	setHostname := func(hostname string) {
		t.Helper()
		current, err := source.Get(ctx, config.Metadata())
		if err != nil {
			t.Fatal(err)
		}
		config = newConfig(hostname)
		*config.Metadata() = *current.Metadata()
		if err := source.Update(ctx, config); err != nil {
			t.Fatal(err)
		}
	}
	setHostname("wrong-node")
	await(CONNECTION_OK, "BOOTING", "second", false)
	setHostname("node")
	await(CONNECTION_OK, "BOOTING", "second", true)
	if err := source.Destroy(ctx, install.Metadata()); err != nil {
		t.Fatal(err)
	}
	await(CONNECTION_OK, "BOOTING", "second", false)
	install = talosruntime.NewUnattendedInstallStatus()
	install.TypedSpec().Phase = talosruntime.UnattendedInstallPhaseInstalled
	if err := source.Create(ctx, install); err != nil {
		t.Fatal(err)
	}
	await(CONNECTION_OK, "BOOTING", "second", true)
	if err := source.Destroy(ctx, config.Metadata()); err != nil {
		t.Fatal(err)
	}
	await(CONNECTION_OK, "BOOTING", "second", false)
	config = newConfig("node")
	if err := source.Create(ctx, config); err != nil {
		t.Fatal(err)
	}
	await(CONNECTION_OK, "BOOTING", "second", true)

	// A repeated event must not produce an update, but the next distinct event must.
	phases <- "second"
	phases <- "third"
	select {
	case got := <-updates:
		if got.Phase["third"] != "START" {
			t.Fatalf("unexpected unchanged status before third event: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for third event")
	}

	current, err := source.Get(ctx, initial.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	current.(*talosruntime.MachineStatus).TypedSpec().Status.UnmetConditions[0].Reason = "changed"
	if err := source.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	current, err = source.Get(ctx, initial.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	current.(*talosruntime.MachineStatus).TypedSpec().Stage = talosruntime.MachineStageRunning
	if err := source.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-updates:
		if got.WatcherState != CONNECTION_OK || got.Stage != "RUNNING" || !got.Installed {
			t.Fatalf("unexpected unchanged status before stage update: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for stage update")
	}
	server.Stop()
	await(CONNECTION_DISCONNECTED, "unknown", "", false)
	startServer()
	await(CONNECTION_OK, "RUNNING", "second", true)

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("node watcher did not stop after cancellation")
	}
}
