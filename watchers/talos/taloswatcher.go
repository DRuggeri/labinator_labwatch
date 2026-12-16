package talos

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	tclient "github.com/siderolabs/talos/pkg/machinery/client"
	tcconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
)

// SEE: https://github.com/siderolabs/talos/blob/main/pkg/machinery/client/client.go
// SEE: https://github.com/siderolabs/talos/blob/main/cmd/talosctl/cmd/talos/events.go
var reconnectDuration = time.Duration(250) * time.Millisecond

type TalosWatcher struct {
	configFile    string
	clusterName   string
	config        *tcconfig.Config
	client        *tclient.Client
	Status        map[string]NodeStatus
	talosContext  *tcconfig.Context
	watchers      map[string]NodeWatcher
	expectedNames map[string]string
	internalChan  chan NodeStatus
	log           *slog.Logger
}

type NodeWatcher struct {
	CurrentStatus NodeStatus
	expectedName  string
	configOpts    []tclient.OptionFunc
	log           *slog.Logger
}

type NodeStatus struct {
	WatcherState    ConnectionState
	Node            string
	Phase           map[string]string
	Tasks           map[string]string
	Services        map[string]ServiceStatus
	Sequences       map[string]string
	Error           error
	Addresses       []string
	Stage           TalosStage
	Installed       bool
	Ready           bool
	UnmetConditions []string
}

type TalosStage string

func StageFromString(stageString string) TalosStage {
	switch stageString {
	case "BOOTING":
		return STAGE_BOOTING
	case "REBOOTING":
		return STAGE_REBOOTING
	case "RUNNING":
		return STAGE_RUNNING
	default:
		return STAGE_UNKNOWN
	}
}

const STAGE_UNKNOWN TalosStage = "unknown"
const STAGE_BOOTING TalosStage = "BOOTING"
const STAGE_REBOOTING TalosStage = "REBOOTING"
const STAGE_RUNNING TalosStage = "RUNNING"

func (s NodeStatus) Clone() NodeStatus {
	s.Phase = maps.Clone(s.Phase)
	s.Tasks = maps.Clone(s.Tasks)
	s.Services = maps.Clone(s.Services)
	s.Sequences = maps.Clone(s.Sequences)
	s.Addresses = slices.Clone(s.Addresses)
	s.UnmetConditions = slices.Clone(s.UnmetConditions)
	return s
}

func (s NodeStatus) equal(other NodeStatus) bool {
	if (s.Error == nil) != (other.Error == nil) || (s.Error != nil && s.Error.Error() != other.Error.Error()) {
		return false
	}
	return s.WatcherState == other.WatcherState &&
		s.Node == other.Node &&
		maps.Equal(s.Phase, other.Phase) &&
		maps.Equal(s.Tasks, other.Tasks) &&
		maps.Equal(s.Services, other.Services) &&
		maps.Equal(s.Sequences, other.Sequences) &&
		slices.Equal(s.Addresses, other.Addresses) &&
		s.Stage == other.Stage &&
		s.Installed == other.Installed &&
		s.Ready == other.Ready &&
		slices.Equal(s.UnmetConditions, other.UnmetConditions)
}

type ServiceStatus struct {
	State      string
	Message    string
	Healthy    HealthState
	LastChange time.Time
}

type HealthState string

const HEALTH_UNKNOWN HealthState = "unknown"
const HEALTH_OK HealthState = "healthy"
const HEALTH_ERR HealthState = "unhealthy"

type ConnectionState string

const CONNECTION_OK ConnectionState = "connected"
const CONNECTION_DISCONNECTED ConnectionState = "disconnected"

func NewTalosWatcher(ctx context.Context, configFile string, clusterName string, expectedNames map[string]string, log *slog.Logger) (*TalosWatcher, error) {
	w := &TalosWatcher{
		clusterName:   clusterName,
		configFile:    configFile,
		expectedNames: maps.Clone(expectedNames),
		Status:        map[string]NodeStatus{},
		watchers:      map[string]NodeWatcher{},
		internalChan:  make(chan NodeStatus),
		log:           log.With("operation", "TalosWatcher"),
	}

	cfg, err := tcconfig.Open(configFile)
	if err != nil {
		return nil, err
	}
	w.config = cfg

	if err := w.ValidCluster(clusterName); err != nil {
		return nil, err
	}

	nodes := cfg.Contexts[clusterName].Nodes
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no nodes defined for Talos context %q", clusterName)
	}
	seen := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		if seen[node] {
			return nil, fmt.Errorf("duplicate node %q in Talos context %q", node, clusterName)
		}
		if w.expectedNames[node] == "" {
			return nil, fmt.Errorf("missing expected hostname for Talos node %q", node)
		}
		seen[node] = true
	}
	for node := range w.expectedNames {
		if !seen[node] {
			return nil, fmt.Errorf("expected node %q is absent from Talos context %q", node, clusterName)
		}
	}

	return w, nil
}

func (w *TalosWatcher) ValidCluster(clusterName string) error {
	if _, ok := w.config.Contexts[clusterName]; !ok {
		return fmt.Errorf("the `%s` context name does not exist in the config file %s", w.clusterName, w.configFile)
	}
	return nil
}

func (w *TalosWatcher) Watch(controlContext context.Context, resultChan chan<- map[string]NodeStatus) {
	var tctx *tcconfig.Context
	var ok bool
	if tctx, ok = w.config.Contexts[w.clusterName]; !ok {
		w.log.Error(fmt.Sprintf("the %s context name does not exist in the config file %s", w.clusterName, w.configFile))
		return
	}
	w.talosContext = tctx

	if len(tctx.Nodes) == 0 {
		w.log.Error(fmt.Sprintf("there are no nodes defined in the %s config file", w.configFile))
		return
	}

	client, err := tclient.New(controlContext, tclient.WithConfig(w.config))
	if err != nil {
		w.log.Error("error creating the client", "error", err.Error())
		return
	}
	w.client = client

	//Create a standalone client that can suffer connects/disconnects without affecting the overall client
	for _, nodeName := range w.talosContext.Nodes {
		backoffConfig := backoff.DefaultConfig
		backoffConfig.MaxDelay = time.Duration(1) * time.Second

		nodeWatcher := NodeWatcher{
			expectedName: w.expectedNames[nodeName],
			CurrentStatus: NodeStatus{
				WatcherState:    CONNECTION_DISCONNECTED,
				Node:            nodeName,
				Phase:           map[string]string{},
				Tasks:           map[string]string{},
				Services:        map[string]ServiceStatus{},
				Sequences:       map[string]string{},
				Addresses:       []string{},
				Stage:           "unknown",
				UnmetConditions: []string{},
			},
			configOpts: []tclient.OptionFunc{
				tclient.WithConfig(w.config),
				tclient.WithContextName(w.clusterName),
				tclient.WithEndpoints(nodeName),
				tclient.WithGRPCDialOptions(grpc.WithConnectParams(
					grpc.ConnectParams{
						Backoff: backoffConfig,
					},
				)),
			},
			log: w.log.With("operation", "NodeWatcher", "node", nodeName),
		}
		go nodeWatcher.Watch(controlContext, w.internalChan)
		w.watchers[nodeName] = nodeWatcher
	}

	w.log.Debug("watcher started")

	for {
		select {
		case <-controlContext.Done():
			return
		case nodeStatus := <-w.internalChan:
			w.Status[nodeStatus.Node] = nodeStatus

			cpy := make(map[string]NodeStatus, len(w.Status))
			for node, status := range w.Status {
				cpy[node] = status.Clone()
			}
			select {
			case resultChan <- cpy:
			case <-controlContext.Done():
				return
			}
		}
	}
}

func watchMachineStatus(ctx context.Context, node string, source state.CoreStateWatcher, update func(*talosruntime.MachineStatus)) error {
	events := make(chan state.Event)
	if err := source.Watch(tclient.WithNode(ctx, node), talosruntime.NewMachineStatus().Metadata(), events); err != nil {
		return fmt.Errorf("start machine status watch: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-events:
			if !ok {
				return fmt.Errorf("machine status watch closed")
			}
			switch event.Type {
			case state.Created, state.Updated:
				status, ok := event.Resource.(*talosruntime.MachineStatus)
				if !ok || status == nil {
					return fmt.Errorf("unexpected machine status resource: %T", event.Resource)
				}
				update(status)
			case state.Destroyed:
				update(nil)
			case state.Errored:
				if event.Error == nil {
					return fmt.Errorf("machine status watch reported an error without details")
				}
				return fmt.Errorf("machine status watch: %w", event.Error)
			}
		}
	}
}

func watchResource[T interface {
	resource.Resource
	comparable
}](ctx context.Context, node string, source state.CoreStateWatcher, pointer resource.Pointer, name string, update func(T)) error {
	events := make(chan state.Event)
	if err := source.Watch(tclient.WithNode(ctx, node), pointer, events); err != nil {
		return fmt.Errorf("start %s watch: %w", name, err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-events:
			if !ok {
				return fmt.Errorf("%s watch closed", name)
			}
			switch event.Type {
			case state.Created, state.Updated:
				status, ok := event.Resource.(T)
				var zero T
				if !ok || status == zero {
					return fmt.Errorf("unexpected %s resource: %T", name, event.Resource)
				}
				update(status)
			case state.Destroyed:
				var zero T
				update(zero)
			case state.Errored:
				if event.Error == nil {
					return fmt.Errorf("%s watch reported an error without details", name)
				}
				return fmt.Errorf("%s watch: %w", name, event.Error)
			}
		}
	}
}

func clearMachineStatus(status *NodeStatus) {
	status.Stage = "unknown"
	status.Ready = false
	status.UnmetConditions = nil
}

func applyMachineStatus(status *NodeStatus, machineStatus *talosruntime.MachineStatus) {
	if machineStatus == nil {
		clearMachineStatus(status)
		return
	}
	spec := machineStatus.TypedSpec()
	stageString := machine.MachineStatusEvent_MachineStage(spec.Stage).String()
	status.Stage = StageFromString(stageString)
	status.Ready = spec.Status.Ready
	status.UnmetConditions = make([]string, 0, len(spec.Status.UnmetConditions))
	for _, condition := range spec.Status.UnmetConditions {
		status.UnmetConditions = append(status.UnmetConditions, condition.Name)
	}
}

func (w NodeWatcher) Watch(controlContext context.Context, resultChan chan<- NodeStatus) {
	log := w.log.With("operation", "TalosWatcher.Watch")
	node := w.CurrentStatus.Node
	var mu sync.Mutex
	var lastPublished NodeStatus
	published := false
	publish := func(ctx context.Context, update func(*NodeStatus)) bool {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		update(&w.CurrentStatus)
		if published && w.CurrentStatus.equal(lastPublished) {
			return true
		}
		snapshot := w.CurrentStatus.Clone()
		publishedSnapshot := snapshot.Clone()
		select {
		case resultChan <- snapshot:
			lastPublished = publishedSnapshot
			published = true
			return true
		case <-ctx.Done():
			return false
		}
	}

	log.Debug("watching")
	if !publish(controlContext, func(*NodeStatus) {}) {
		return
	}

	for controlContext.Err() == nil {
		watchContext, killWatch := context.WithCancel(controlContext)
		nodeClient, err := tclient.New(watchContext, w.configOpts...)
		if err != nil {
			log.Error("error creating node client", "error", err)
			killWatch()
		} else {
			var hostnameMatches, installationComplete bool
			refreshInstalled := func(status *NodeStatus) {
				status.Installed = hostnameMatches && installationComplete
			}
			connectionDone := make(chan struct{})
			go func() {
				defer close(connectionDone)
				conn := nodeClient.Conn()
				wasReady := false
				for {
					connState := conn.GetState()
					if wasReady && connState != connectivity.Ready {
						killWatch()
						return
					}
					newState := CONNECTION_DISCONNECTED
					bail := false
					switch connState {
					case connectivity.Connecting:
					case connectivity.Ready:
						newState = CONNECTION_OK
						wasReady = true
					case connectivity.Idle:
						conn.Connect()
					case connectivity.TransientFailure, connectivity.Shutdown:
						bail = true
					default:
						bail = true
					}

					if bail {
						killWatch()
						return
					}
					if !publish(watchContext, func(status *NodeStatus) {
						if status.WatcherState != newState {
							log.Debug("detected state change", "old", status.WatcherState, "new", newState)
							status.WatcherState = newState
							if newState == CONNECTION_DISCONNECTED {
								clearMachineStatus(status)
								status.Installed = false
							}
						}
					}) {
						return
					}
					if !conn.WaitForStateChange(watchContext, connState) {
						return
					}
				}
			}()

			statusDone := make(chan struct{})
			go func() {
				defer close(statusDone)
				for watchContext.Err() == nil {
					statusCtx, cancel := context.WithCancel(watchContext)
					err := watchMachineStatus(statusCtx, node, nodeClient.COSI, func(current *talosruntime.MachineStatus) {
						publish(statusCtx, func(status *NodeStatus) {
							applyMachineStatus(status, current)
						})
					})
					cancel()
					if watchContext.Err() != nil {
						return
					}
					log.Debug("machine status watch failed", "error", err)
					publish(watchContext, func(status *NodeStatus) {
						clearMachineStatus(status)
					})
					select {
					case <-watchContext.Done():
						return
					case <-time.After(reconnectDuration):
					}
				}
			}()

			configDone := make(chan struct{})
			go func() {
				defer close(configDone)
				for watchContext.Err() == nil {
					configCtx, cancel := context.WithCancel(watchContext)
					pointer := resource.NewMetadata(configresource.NamespaceName, configresource.MachineConfigType, configresource.ActiveID, resource.VersionUndefined)
					err := watchResource(configCtx, node, nodeClient.COSI, pointer, "active machine config", func(config *configresource.MachineConfig) {
						publish(configCtx, func(status *NodeStatus) {
							hostnameMatches = false
							if config != nil && config.Config() != nil {
								hostname := config.Config().NetworkHostnameConfig()
								hostnameMatches = hostname != nil && hostname.Hostname() == w.expectedName
								if hostname != nil && !hostnameMatches {
									log.Debug("active machine config hostname does not match", "expected", w.expectedName, "actual", hostname.Hostname())
								}
							}
							refreshInstalled(status)
						})
					})
					cancel()
					if watchContext.Err() != nil {
						return
					}
					log.Debug("active machine config watch failed", "error", err)
					publish(watchContext, func(status *NodeStatus) {
						hostnameMatches = false
						refreshInstalled(status)
					})
					select {
					case <-watchContext.Done():
						return
					case <-time.After(reconnectDuration):
					}
				}
			}()

			installDone := make(chan struct{})
			go func() {
				defer close(installDone)
				for watchContext.Err() == nil {
					installCtx, cancel := context.WithCancel(watchContext)
					err := watchResource(installCtx, node, nodeClient.COSI, talosruntime.NewUnattendedInstallStatus().Metadata(), "unattended install status", func(install *talosruntime.UnattendedInstallStatus) {
						if install != nil && install.TypedSpec().Phase == talosruntime.UnattendedInstallPhaseFailed {
							log.Warn("unattended installation failed", "error", install.TypedSpec().Error)
						}
						publish(installCtx, func(status *NodeStatus) {
							installationComplete = install != nil && install.TypedSpec().Phase == talosruntime.UnattendedInstallPhaseInstalled
							refreshInstalled(status)
						})
					})
					cancel()
					if watchContext.Err() != nil {
						return
					}
					log.Debug("unattended install status watch failed", "error", err)
					publish(watchContext, func(status *NodeStatus) {
						installationComplete = false
						refreshInstalled(status)
					})
					select {
					case <-watchContext.Done():
						return
					case <-time.After(reconnectDuration):
					}
				}
			}()

			err = nodeClient.EventsWatch(watchContext, func(events <-chan tclient.Event) {
				for {
					select {
					case <-watchContext.Done():
						return
					case event, ok := <-events:
						if !ok {
							return
						}
						if !publish(watchContext, func(status *NodeStatus) {
							switch msg := event.Payload.(type) {
							case *machine.SequenceEvent:
								if msg.Error != nil {
									status.Sequences[msg.Sequence] = msg.GetError().GetMessage()
								} else {
									status.Sequences[msg.Sequence] = msg.GetAction().String()
								}
							case *machine.PhaseEvent:
								status.Phase[msg.GetPhase()] = msg.GetAction().String()
							case *machine.TaskEvent:
								status.Tasks[msg.GetTask()] = msg.GetAction().String()
							case *machine.ServiceStateEvent:
								health, lastChange := getHealthInfo(msg.GetHealth())
								status.Services[msg.GetService()] = ServiceStatus{
									State: msg.GetAction().String(), Message: msg.GetMessage(),
									Healthy: health, LastChange: lastChange,
								}
							case *machine.ConfigLoadErrorEvent:
								status.Error = fmt.Errorf("config load: %s", msg.GetError())
							case *machine.ConfigValidationErrorEvent:
								status.Error = fmt.Errorf("config validation: %s", msg.GetError())
							case *machine.AddressEvent:
								status.Addresses = msg.GetAddresses()
							}
						}) {
							return
						}
					}
				}
			})
			if watchContext.Err() == nil {
				if err != nil {
					log.Debug("Talos event watch failed", "error", err)
				} else {
					log.Warn("Talos event watch ended")
				}
			}
			killWatch()
			<-connectionDone
			<-statusDone
			<-configDone
			<-installDone
			if err := nodeClient.Close(); err != nil {
				log.Warn("failed to close node client", "error", err)
			}
			publish(controlContext, func(status *NodeStatus) {
				status.WatcherState = CONNECTION_DISCONNECTED
				clearMachineStatus(status)
				status.Installed = false
			})
		}

		select {
		case <-controlContext.Done():
			return
		case <-time.After(reconnectDuration):
		}
	}
}

func getHealthInfo(h *machine.ServiceHealth) (HealthState, time.Time) {
	health := HEALTH_UNKNOWN
	if h == nil {
		return health, time.Time{}
	}
	if !h.Unknown {
		if h.Healthy {
			health = HEALTH_OK
		} else {
			health = HEALTH_ERR
		}
	}
	return health, h.LastChange.AsTime()
}
