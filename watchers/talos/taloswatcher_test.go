package talos

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"

	cosiapi "github.com/cosi-project/runtime/api/v1alpha1"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	cosiserver "github.com/cosi-project/runtime/pkg/state/protobuf/server"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	tclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"
)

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
	initial.TypedSpec().Stage = talosruntime.MachineStageRunning
	initial.TypedSpec().Status.UnmetConditions = []talosruntime.UnmetCondition{{Name: "services", Reason: "initial"}}
	if err := source.Create(ctx, initial); err != nil {
		t.Fatal(err)
	}

	phases := make(chan string)
	volume := block.NewVolumeStatus(block.NamespaceName, constants.StatePartitionLabel)
	volume.TypedSpec().Phase = block.VolumePhaseWaiting
	if err := source.Create(ctx, volume); err != nil {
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
				if got.Stage == STAGE_RUNNING && !installed && want == CONNECTION_OK && stage == "unknown" {
					t.Fatalf("published RUNNING before STATE volume was determined: %+v", got)
				}
				if got.WatcherState == want && got.Stage == stage && got.Installed == installed && (phase == "" || got.Phase[phase] == "START") {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for state %s, stage %s, phase %s, installed %t", want, stage, phase, installed)
			}
		}
	}

	await(CONNECTION_OK, "unknown", "second", false)
	setVolumePhase := func(phase block.VolumePhase) {
		t.Helper()
		current, err := source.Get(ctx, volume.Metadata())
		if err != nil {
			t.Fatal(err)
		}
		current.(*block.VolumeStatus).TypedSpec().Phase = phase
		if err := source.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	setVolumePhase(block.VolumePhaseReady)
	await(CONNECTION_OK, "RUNNING", "second", true)
	setVolumePhase(block.VolumePhaseMissing)
	await(CONNECTION_OK, "RUNNING", "second", false)
	setVolumePhase(block.VolumePhaseReady)
	await(CONNECTION_OK, "RUNNING", "second", true)
	if err := source.Destroy(ctx, volume.Metadata()); err != nil {
		t.Fatal(err)
	}
	await(CONNECTION_OK, "unknown", "second", false)
	volume = block.NewVolumeStatus(block.NamespaceName, constants.StatePartitionLabel)
	volume.TypedSpec().Phase = block.VolumePhaseReady
	if err := source.Create(ctx, volume); err != nil {
		t.Fatal(err)
	}
	await(CONNECTION_OK, "RUNNING", "second", true)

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
	current.(*talosruntime.MachineStatus).TypedSpec().Stage = talosruntime.MachineStageBooting
	if err := source.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-updates:
		if got.WatcherState != CONNECTION_OK || got.Stage != "BOOTING" || !got.Installed {
			t.Fatalf("unexpected unchanged status before stage update: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for stage update")
	}
	server.Stop()
	await(CONNECTION_DISCONNECTED, "unknown", "", false)
	startServer()
	await(CONNECTION_OK, "BOOTING", "second", true)

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("node watcher did not stop after cancellation")
	}
}
