package talosinitializer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DRuggeri/labwatch/labnodestatus"

	"github.com/DRuggeri/labwatch/lablinkmanager"
	"github.com/DRuggeri/labwatch/powerman"
	"github.com/DRuggeri/labwatch/watchers/callbacks"
	"github.com/DRuggeri/labwatch/watchers/port"
	"github.com/DRuggeri/labwatch/watchers/talos"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type TalosInitializer struct {
	scenarioConfig   map[string]ScenarioConfig
	scenariosBaseDir string
	lastLabFile      string
	lastStepStart    time.Time
	log              *slog.Logger
	k8sContext       string
	portStatuses     chan port.PortStatus
	cbStatuses       chan callbacks.CallbackStatus
	statusChan       chan InitializerStatus
}

type InitializerStatus struct {
	LabName                string
	NumHypervisors         int
	InitializedHypervisors int
	NumNodes               int
	InitializedNodes       int
	NumPods                int
	InitializedPods        int
	CurrentStep            string
	Failed                 bool
	TimeSpent              map[string]int
	LabNodeStatus          labnodestatus.LabNodeStatus
}

type ScenarioConfig struct {
	Nodes map[string]NodeConfig `yaml:"nodes"`
}

type NodeConfig struct {
	IP          string         `yaml:"ip"`
	MAC         string         `yaml:"mac"`
	Name        string         `yaml:"name"`
	NodeName    string         `yaml:"nodename"`
	Role        string         `yaml:"role"`
	Type        string         `yaml:"type"`
	InstallDisk string         `yaml:"installdisk"`
	Hypervisor  HypervisorInfo `yaml:"hypervisor"`
	configFile  string
}

type HypervisorInfo struct {
	Name string `yaml:"name"`
	IP   string `yaml:"ip"`
	MAC  string `yaml:"mac"`
}

func NewTalosInitializer(scenarioConfigFile string, scenariosBaseDir string, k8sContext string, log *slog.Logger) (*TalosInitializer, error) {
	d, err := os.ReadFile(scenarioConfigFile)
	if err != nil {
		return nil, err
	}

	cfg := map[string]ScenarioConfig{}
	err = yaml.Unmarshal(d, &cfg)
	if err != nil {
		return nil, err
	}

	// Add in node names from key for ease of reference later
	for scenarioName, scenarioCfg := range cfg {
		for name, nodeCfg := range scenarioCfg.Nodes {
			if nodeCfg.Type == "hypervisor" {
				continue
			}

			nodeCfg.Name = name
			nodeCfg.configFile = filepath.Join(scenariosBaseDir, scenarioName, fmt.Sprintf("node-%s.yaml", name))
			scenarioCfg.Nodes[name] = nodeCfg
		}
	}

	valid := []string{}
	for k := range cfg {
		valid = append(valid, k)
	}
	log.Info("TalosInitializer configured", "scenarios", valid)

	return &TalosInitializer{
		scenarioConfig:   cfg,
		scenariosBaseDir: scenariosBaseDir,
		lastLabFile:      filepath.Join(scenariosBaseDir, "lastlab"),
		k8sContext:       k8sContext,
		log:              log.With("operation", "TalosInitializer"),
		portStatuses:     make(chan port.PortStatus, 5),
		cbStatuses:       make(chan callbacks.CallbackStatus, 5),
		statusChan:       make(chan InitializerStatus, 5),
	}, nil
}

func (i *TalosInitializer) GetTalosNodeNames(scenario string) (map[string]string, error) {
	config, ok := i.scenarioConfig[scenario]
	if !ok {
		return nil, fmt.Errorf("scenario %q does not exist", scenario)
	}
	names := make(map[string]string)
	for name, node := range config.Nodes {
		if node.Type == "hypervisor" {
			continue
		}
		if node.IP == "" {
			return nil, fmt.Errorf("node %q has no IP address", name)
		}
		if previous, exists := names[node.IP]; exists {
			return nil, fmt.Errorf("nodes %q and %q share IP address %q", previous, name, node.IP)
		}
		names[node.IP] = name
	}
	return names, nil
}

// GetScenarioConfig returns a copy of the configured scenario.
func (i *TalosInitializer) GetScenarioConfig(scenario string) (ScenarioConfig, error) {
	config, ok := i.scenarioConfig[scenario]
	if !ok {
		return ScenarioConfig{}, fmt.Errorf("scenario %q does not exist", scenario)
	}
	config.Nodes = maps.Clone(config.Nodes)
	return config, nil
}

func (i *TalosInitializer) GetWatchEndpoints(scenario string) ([]string, error) {
	endpoints := []string{}
	config, ok := i.scenarioConfig[scenario]
	if !ok {
		return nil, fmt.Errorf("the scenario %s does not exist", scenario)
	}

	hypervisors, nodes := config.GetHypervisorsAndNodes()

	for _, cfg := range hypervisors {
		endpoints = append(endpoints, fmt.Sprintf("%s:22", cfg.IP))
	}

	for _, cfg := range nodes {
		endpoints = append(endpoints, fmt.Sprintf("%s:50000", cfg.IP))
	}
	return endpoints, nil
}

func (i *TalosInitializer) GetPortChan() chan<- port.PortStatus {
	return i.portStatuses
}

func (i *TalosInitializer) GetCBChan() chan<- callbacks.CallbackStatus {
	return i.cbStatuses
}

func (i *TalosInitializer) GetStatusUpdateChan() <-chan InitializerStatus {
	return i.statusChan
}

func (i *TalosInitializer) GetLastLab() string {
	lastLab, _ := os.ReadFile(i.lastLabFile)
	return string(lastLab)
}

func (i *TalosInitializer) updateStep(s *InitializerStatus, step string, log *slog.Logger) {
	if s.CurrentStep == step {
		return
	}
	now := time.Now()
	dur := now.Sub(i.lastStepStart)
	s.TimeSpent[s.CurrentStep] = int(dur.Seconds())

	i.lastStepStart = time.Now()
	s.CurrentStep = step
	log.Info("initialization state updated", "step", s.CurrentStep, "lastStepDuration", dur)
	i.sendStatusUpdate(*s)
}

// Clone returns a copy that does not share the TimeSpent map
func (s InitializerStatus) Clone() InitializerStatus {
	s.TimeSpent = maps.Clone(s.TimeSpent)
	return s
}

func (i *TalosInitializer) sendStatusUpdate(s InitializerStatus) {
	s = s.Clone()
	select {
	case i.statusChan <- s:
	default:
		// No listeners - avoid blocking
		i.log.Debug("discarding status update - would block", "len", len(i.statusChan), "cap", cap(i.statusChan))
	}
}

func (i *TalosInitializer) Initialize(controlContext context.Context, scenario string, labMan *lablinkmanager.LinkManager, pMan *powerman.PowerManager) {
	config, ok := i.scenarioConfig[scenario]
	log := i.log.With("scenario", scenario)

	if !ok {
		log.Error("scenario does not exist")
		return
	}
	talosConfig := filepath.Join(i.scenariosBaseDir, scenario, "talosconfig")

	hypervisors, nodes := config.GetHypervisorsAndNodes()
	nodesByHypervisor, err := groupNodesByHypervisor(hypervisors, nodes)
	if err != nil {
		log.Error("invalid hypervisor configuration", "error", err)
		i.sendStatusUpdate(InitializerStatus{LabName: scenario, Failed: true})
		return
	}

	nodeNameByIP, err := i.GetTalosNodeNames(scenario)
	if err != nil {
		log.Error("invalid node names", "error", err)
		i.sendStatusUpdate(InitializerStatus{LabName: scenario, Failed: true})
		return
	}

	b, _ := os.ReadFile(i.lastLabFile)
	lastLab := string(b)
	labHasPhysicalNodes := false
	needDiskWipe := false
	diskWipeDone := make(chan struct{})

	nodeEndpointMap := map[string]NodeConfig{}
	hypervisorEndpointMap := map[string]NodeConfig{}
	waitingNodes := map[string]NodeConfig{}
	diskWipeMap := map[string]NodeConfig{}

	i.lastStepStart = time.Now()

	// Drain any port or callback updates on the chans to start fresh
	// Store as a func to do it again later in case of disk wipe
	drainChans := func() {
	DRAIN:
		for {
			select {
			case <-i.portStatuses:
			case <-i.cbStatuses:
			default:
				break DRAIN
			}
		}
	}
	drainChans()

	for _, cfg := range hypervisors {
		hypervisorEndpointMap[fmt.Sprintf("%s:22", cfg.IP)] = cfg
	}

	for _, cfg := range nodes {
		nodeEndpointMap[fmt.Sprintf("%s:50000", cfg.IP)] = cfg
		waitingNodes[cfg.Name] = cfg

		// Physical or hypervisor nodes are bare metal so their disk needs to be
		// wiped before launching a lab using a physical Talos node. This is only
		// required for a Talos node (since the hypervisors autowipe), but it doesn't
		// hurt to do all of them if we have to do one of them
		switch cfg.Type {
		case "physical":
			labHasPhysicalNodes = true
			fallthrough
		case "hypervisor":
			diskWipeMap[cfg.IP] = cfg
		}
	}

	if labHasPhysicalNodes && (strings.Contains(lastLab, "hybrid") || strings.Contains(lastLab, "physical")) {
		needDiskWipe = true
	}

	log.Info("initializing scenario", "numHypervisors", len(hypervisors), "numNodes", len(nodes), "labHasPhysicalNodes", labHasPhysicalNodes, "needDiskWipe", needDiskWipe)

	// Always consume the callbacks to avoid blocking the main loop
	go func() {
		log := i.log.With("operation", "initializerCallbackLoop")
		diskWipeComplete := false
		for {
			select {
			case <-controlContext.Done():
				return
			case s := <-i.cbStatuses:
				log.Debug("received callback")
				if needDiskWipe {
					tmp := true
					for ip := range diskWipeMap {
						if s.KVPairs[ip] == nil || s.KVPairs[ip]["wipe"] == "" {
							tmp = false
						}
					}

					if tmp && !diskWipeComplete {
						log.Info("disk wipes complete")
						labMan.EnableLab()
						diskWipeComplete = true
						close(diskWipeDone)
					}
				}
			}
		}
	}()

	// We need to wipe disks first - start that now while secret generation runs
	if needDiskWipe {
		labMan.EnableDiskWipe()
		pMan.TurnOn(powerman.PALL)
	}

	initStatus := &InitializerStatus{
		NumHypervisors: len(hypervisors),
		NumNodes:       len(nodes),
		CurrentStep:    "init",
		LabName:        scenario,
		TimeSpent:      map[string]int{},
		LabNodeStatus: labnodestatus.LabNodeStatus{
			LeftMonitor:  labnodestatus.LabNodeStatePreparing,
			RightMonitor: labnodestatus.LabNodeStatePreparing,
			Statusinator: labnodestatus.LabNodeStatePreparing,
		},
	}
	i.updateStep(initStatus, "secret gen", log)

	// Set up the configs
	command := localScriptCommand(controlContext, filepath.Join(i.scenariosBaseDir, scenario, "generate.sh"))
	result, err := runLocalScript(controlContext, command, log)
	log.Debug("run result", "command", command, "error", err, "output", string(result))
	if controlContext.Err() != nil {
		return
	}
	if err != nil || !strings.Contains(string(result), "Victory is mine!") {
		log.Error("secret generation failed", "output", string(result))
		initStatus.Failed = true
		i.sendStatusUpdate(*initStatus)
		return
	}

	if needDiskWipe {
		select {
		case <-diskWipeDone:
		default:
			i.updateStep(initStatus, "disk wipe", log)
			err := finishDiskWipe(controlContext, diskWipeDone,
				func() error { return pMan.TurnOff(powerman.PALL) },
				func() bool { return pMan.PortIsOff(powerman.PALL) })
			if err != nil {
				if controlContext.Err() == nil {
					log.Error("failed to finish disk wipe", "error", err)
					initStatus.Failed = true
					i.sendStatusUpdate(*initStatus)
				}
				return
			}
			drainChans()
		}
	}
	if controlContext.Err() != nil {
		return
	}

	// Boot the boxes! We also set the lastlab so we can know if the disks
	// potentially need to be wiped
	initStatus.LabNodeStatus.LeftMonitor = labnodestatus.LabNodeStateReady
	//initStatus.LabNodeStatus.RightMonitor = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Statusinator = labnodestatus.LabNodeStateReady
	i.updateStep(initStatus, "powerup", log)
	err = os.WriteFile(i.lastLabFile, []byte(scenario), 0644)
	if err != nil {
		log.Error("failed to write lastlab file", "file", i.lastLabFile, "error", err.Error())
	}
	pMan.TurnOn(powerman.PALL)

	step := "booting-nodes"
	if len(hypervisors) > 0 {
		step = "booting-hypervisors"
	}
	i.updateStep(initStatus, step, log)

	log.Debug("entering initialization loop")
	nextDebugStatus := time.Now().Add(5 * time.Second)
	currentStatus := port.PortStatus{}

	tWatcherCtx, tWatcherStop := context.WithCancel(controlContext)
	defer tWatcherStop()
	tWatcher, err := talos.NewTalosWatcher(tWatcherCtx, talosConfig, scenario, nodeNameByIP, log)
	if err != nil {
		log.Error("creating talos watcher failed", "error", err.Error())
		initStatus.Failed = true
		i.sendStatusUpdate(*initStatus)
		return

	}

	tInfo := make(chan map[string]talos.NodeStatus)
	go func() {
		defer close(tInfo)
		tWatcher.Watch(tWatcherCtx, tInfo)
	}()

	// grab the list of items we are waiting on
	waitingHypervisors := maps.Clone(hypervisorEndpointMap)
INITLOOP:
	for {
		select {
		case <-controlContext.Done():
			return
		case s, ok := <-tInfo:
			if !ok {
				if controlContext.Err() == nil {
					log.Error("Talos watcher stopped unexpectedly")
					initStatus.Failed = true
					i.sendStatusUpdate(*initStatus)
				}
				return
			}
			log.Debug("talos status change detected", "status", s)
			statusCopy := make(map[string]talos.NodeStatus)
			for k, v := range s {
				statusCopy[k] = v.Clone()
			}

			for ip, status := range statusCopy {
				if status.WatcherState != talos.CONNECTION_OK || !status.Installed {
					continue
				}
				if node, ok := nodeNameByIP[ip]; ok {
					if _, waiting := waitingNodes[node]; waiting {
						log.Info("node is up", "name", node)
						initStatus.InitializedNodes++
						delete(waitingNodes, node)
					}
				} else {
					log.Warn("talos watcher saw an unexpected IP come up", "ip", ip)
				}
			}

			// All done initializing stuff?
			if len(waitingHypervisors) == 0 {
				step = "booting-nodes"
				if len(waitingNodes) == 0 {
					break INITLOOP
				}
			} else {
				step = "booting-hypervisors"
			}

			i.updateStep(initStatus, step, log)
			i.sendStatusUpdate(*initStatus)
		case s := <-i.portStatuses:
			log.Debug("port status change detected", "status", s)
			endpointsUp := []string{}
			endpointsDown := []string{}
			statusCopy := port.PortStatus{}

			// Get list of ports that came up
			for endpoint, up := range s {
				statusCopy[endpoint] = up

				if !currentStatus[endpoint] && up {
					endpointsUp = append(endpointsUp, endpoint)
					log.Debug("endpoint has come up", "endpoint", endpoint)
					setLabNodeState(&initStatus.LabNodeStatus, nodeEndpointMap[endpoint], labnodestatus.LabNodeStateProvisioning)
				} else if currentStatus[endpoint] && !up {
					endpointsDown = append(endpointsDown, endpoint)
					log.Warn("endpoint has gone down", "endpoint", endpoint)
					setLabNodeState(&initStatus.LabNodeStatus, nodeEndpointMap[endpoint], labnodestatus.LabNodeStateBooting)
				} else if currentStatus[endpoint] == up {
					log.Debug("endpoint status unchanged", "endpoint", endpoint)
				} else {
					log.Warn("Unexpected port status", "endpoint", endpoint, "current", currentStatus[endpoint], "new", up)
				}
			}

			// Take the next action on the port
			for _, endpoint := range endpointsDown {
				hypervisor, isHypervisor := hypervisorEndpointMap[endpoint]

				if _, ok := waitingHypervisors[endpoint]; isHypervisor && !ok {
					log.Warn("hypervisor is down after reporting up", "ip", hypervisor.IP)
					waitingHypervisors[endpoint] = hypervisor
					initStatus.InitializedHypervisors--
				} else if node, ok := nodeEndpointMap[endpoint]; ok {
					log.Warn("node is down after reporting up", "name", node.Name)
				} else {
					log.Error("discarding port down information because it is not a known hypervisor or node", "endpoint", endpoint)
				}
			}
			for _, endpoint := range endpointsUp {
				if cfg, ok := waitingHypervisors[endpoint]; ok {
					vms := nodesByHypervisor[cfg.NodeName]
					log.Info(fmt.Sprintf("hypervisor is up - starting %d VMs", len(vms)), "ip", cfg.IP)
					delete(waitingHypervisors, endpoint)
					initStatus.InitializedHypervisors++
					go StartVMsOnHypervisor(controlContext, cfg.IP, vms, log)
					setLabNodeState(&initStatus.LabNodeStatus, cfg, labnodestatus.LabNodeStateProvisioning)
				} else if node, ok := nodeEndpointMap[endpoint]; ok {
					log.Debug("node IP is up", "name", node.Name)
				} else {
					log.Error("discarding port up information because it is not a known hypervisor or node", "endpoint", endpoint)
				}
			}

			// Copy statuses
			currentStatus = statusCopy

			// All done initializing stuff?
			if len(waitingHypervisors) == 0 {
				step = "booting-nodes"
				if len(waitingNodes) == 0 {
					break INITLOOP
				}
			} else {
				step = "booting-hypervisors"
			}

			i.updateStep(initStatus, step, log)
			i.sendStatusUpdate(*initStatus)
		default:
			// Not cancelled and no port updates - emit a status update for debug?
			time.Sleep(100 * time.Millisecond)
			if nextDebugStatus.After(time.Now()) {
				continue INITLOOP
			}
		}

		todoHypervisors := []string{}
		for n := range waitingHypervisors {
			todoHypervisors = append(todoHypervisors, n)
		}
		slices.Sort(todoHypervisors)

		todoNodes := []string{}
		for n := range waitingNodes {
			todoNodes = append(todoNodes, n)
		}
		slices.Sort(todoNodes)

		log.Debug("initializations to complete",
			"numHypervisors", len(waitingHypervisors),
			"numNodes", len(waitingNodes),
			"hypervisors", strings.Join(todoHypervisors, ","),
			"nodes", strings.Join(todoNodes, ","),
		)
		nextDebugStatus = time.Now().Add(5 * time.Second)
	}
	log.Debug("completed initialization loop")

	// We're done blocking on port updates - start discarding them
	go func() {
		for {
			select {
			case <-controlContext.Done():
				return
			case s := <-i.portStatuses:
				log.Debug("port status change ignored post-init", "status", s)
			}
		}
	}()

	// All the nodes have been reconfigured so we can now bootstrap via any control plane node
	for name, node := range config.Nodes {
		if node.Role == "controlplane" {
			initStatus.LabNodeStatus.Node1 = labnodestatus.LabNodeStateSetup
			initStatus.LabNodeStatus.Node2 = labnodestatus.LabNodeStateSetup
			initStatus.LabNodeStatus.Node3 = labnodestatus.LabNodeStateSetup
			initStatus.LabNodeStatus.Node4 = labnodestatus.LabNodeStateSetup
			initStatus.LabNodeStatus.Node5 = labnodestatus.LabNodeStateSetup
			initStatus.LabNodeStatus.Node6 = labnodestatus.LabNodeStateSetup
			i.updateStep(initStatus, "bootstrapping", log)
			log.Info("bootstrapping Kubernetes through control plane node", "node", name)
			err = BootstrapEtcd(controlContext, talosConfig, node.IP, scenario, i.k8sContext, log)
			if controlContext.Err() != nil {
				return
			}
			if err != nil {
				log.Error("bootstrapping etcd failed", "error", err.Error())
				initStatus.Failed = true
				i.sendStatusUpdate(*initStatus)
				return
			}
			break
		}
	}

	// Start watching pods as soon as we can run kubectl
	podWatchCtx, podWatchCancel := context.WithCancel(controlContext)
	defer podWatchCancel()
	go i.watchPods(podWatchCtx, initStatus, log)

	// Install additional stuff
	initStatus.LabNodeStatus.Node1 = labnodestatus.LabNodeStateInitializing
	initStatus.LabNodeStatus.Node2 = labnodestatus.LabNodeStateInitializing
	initStatus.LabNodeStatus.Node3 = labnodestatus.LabNodeStateInitializing
	initStatus.LabNodeStatus.Node4 = labnodestatus.LabNodeStateInitializing
	initStatus.LabNodeStatus.Node5 = labnodestatus.LabNodeStateInitializing
	initStatus.LabNodeStatus.Node6 = labnodestatus.LabNodeStateInitializing
	i.updateStep(initStatus, "finalizing", log)
	err = FinalizeInstall(controlContext, log)
	if controlContext.Err() != nil {
		return
	}
	if err != nil {
		log.Error("finalizing install failed", "output", string(result))
		initStatus.Failed = true
		i.sendStatusUpdate(*initStatus)
		return
	}

	initStatus.LabNodeStatus.Node1 = labnodestatus.LabNodeStateFinalizing
	initStatus.LabNodeStatus.Node2 = labnodestatus.LabNodeStateFinalizing
	initStatus.LabNodeStatus.Node3 = labnodestatus.LabNodeStateFinalizing
	initStatus.LabNodeStatus.Node4 = labnodestatus.LabNodeStateFinalizing
	initStatus.LabNodeStatus.Node5 = labnodestatus.LabNodeStateFinalizing
	initStatus.LabNodeStatus.Node6 = labnodestatus.LabNodeStateFinalizing
	i.updateStep(initStatus, "starting", log)
	log.Info("awaiting pod starts")
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for initStatus.NumPods != 0 && initStatus.NumPods != initStatus.InitializedPods {
		select {
		case <-controlContext.Done():
			log.Error("context canceled while awaiting pod starts", "err", controlContext.Err())
			return
		case <-ticker.C:
		}
	}

	podWatchCancel()

	initStatus.LabNodeStatus.LeftMonitor = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.RightMonitor = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Statusinator = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Node1 = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Node2 = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Node3 = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Node4 = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Node5 = labnodestatus.LabNodeStateReady
	initStatus.LabNodeStatus.Node6 = labnodestatus.LabNodeStateReady
	i.updateStep(initStatus, "done", log)
	log.Info("initialization complete")
}

func (config ScenarioConfig) GetHypervisorsAndNodes() ([]NodeConfig, []NodeConfig) {
	hypervisors := []NodeConfig{}
	nodes := []NodeConfig{}

	for _, cfg := range config.Nodes {
		if cfg.Type == "hypervisor" {
			hypervisors = append(hypervisors, cfg)
			continue
		}

		nodes = append(nodes, cfg)
	}

	return hypervisors, nodes
}

func setLabNodeState(status *labnodestatus.LabNodeStatus, node NodeConfig, state labnodestatus.LabNodeState) {
	switch node.NodeName {
	case "node1":
		status.Node1 = state
	case "node2":
		status.Node2 = state
	case "node3":
		status.Node3 = state
	case "node4":
		status.Node4 = state
	case "node5":
		status.Node5 = state
	case "node6":
		status.Node6 = state
	}
}

func groupNodesByHypervisor(hypervisors, nodes []NodeConfig) (map[string][]NodeConfig, error) {
	grouped := make(map[string][]NodeConfig, len(hypervisors))
	for _, hypervisor := range hypervisors {
		if hypervisor.NodeName == "" {
			return nil, fmt.Errorf("hypervisor %q has no nodename", hypervisor.Name)
		}
		if _, exists := grouped[hypervisor.NodeName]; exists {
			return nil, fmt.Errorf("duplicate hypervisor nodename %q", hypervisor.NodeName)
		}
		grouped[hypervisor.NodeName] = nil
	}
	for _, node := range nodes {
		if node.Type != "virtual" {
			continue
		}
		if _, exists := grouped[node.Hypervisor.Name]; !exists {
			return nil, fmt.Errorf("virtual node %q references unknown hypervisor %q", node.Name, node.Hypervisor.Name)
		}
		grouped[node.Hypervisor.Name] = append(grouped[node.Hypervisor.Name], node)
	}
	return grouped, nil
}

func waitContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func finishDiskWipe(ctx context.Context, done <-chan struct{}, turnOff func() error, isOff func() bool) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := turnOff(); err != nil {
		return err
	}
	for !isOff() {
		if err := waitContext(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return waitContext(ctx, time.Second)
}

func localScriptCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var once sync.Once
	var cancelErr error
	cmd.Cancel = func() error {
		once.Do(func() {
			cancelErr = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if cancelErr == syscall.ESRCH {
				cancelErr = os.ErrProcessDone
			}
		})
		return cancelErr
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func runLocalScript(ctx context.Context, cmd *exec.Cmd, log *slog.Logger) ([]byte, error) {
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	cancel := func() {
		if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			log.Error("failed to stop script process group", "command", cmd, "error", err)
		}
	}
	// Keep watching after the script exits while descendants still hold its output pipes.
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			cancel()
		case <-done:
		}
	}()

	err := cmd.Wait()
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		cancel()
	}
	close(done)
	<-watcherDone
	if ctx.Err() != nil {
		return output.Bytes(), ctx.Err()
	}
	return output.Bytes(), err
}

func StartVMsOnHypervisor(ctx context.Context, ip string, nodes []NodeConfig, log *slog.Logger) {
	for i, node := range nodes {
		for {
			startCommand := "" +
				fmt.Sprintf("virsh destroy %s", node.Name) +
				fmt.Sprintf(";virsh undefine %s --remove-all-storage", node.Name) +
				fmt.Sprintf(";qemu-img create -f qcow2 /var/lib/libvirt/images/%s.qcow2 10G", node.Name) +
				fmt.Sprintf(";virt-install --name %s", node.Name) +
				fmt.Sprintf("  --disk /var/lib/libvirt/images/%s.qcow2,device=disk,bus=virtio", node.Name) +
				fmt.Sprintf("  --graphics vnc,listen=0.0.0.0,port=%d", 5901+i) +
				fmt.Sprintf("  --network network=default,model=virtio,mac=%s", node.MAC) +
				fmt.Sprintf("  --console file,path=/var/log/vm-console-%s.log", node.Name) +
				"              --memory 2048 --vcpus 2 --os-variant ubuntu22.10 --virt-type kvm" +
				"              --boot network,useserial=on --noautoconsole --import --events on_crash=restart" +
				fmt.Sprintf(";virsh autostart %s", node.Name)

				/*
					Error message in /var/log/vm-console-w4-virtual.log:
					iPXE 1.0.0+git-20190125.36a4c85-5.1 -- Open Source Network Boot Firmware -- http
					://ipxe.org
					Features: DNS HTTP iSCSI NFS TFTP AoE ELF MBOOT PXE bzImage Menu PXEXT

					net0: de:ad:be:ef:30:04 using virtio-net on 0000:01:00.0 (open)
					[Link:up, TX:0 TXE:0 RX:0 RXE:0]
					Configuring (net0 de:ad:be:ef:30:04).................. ok
					net0: 192.168.122.34/255.255.255.0 gw 192.168.122.1
					net0: fd00:ab:cd:0:dcad:beff:feef:3004/64
					net0: fe80::dcad:beff:feef:3004/64
					Next server: 192.168.122.3
					Filename: http://boss.local/chain-boot.ipxe
					http://boss.local/chain-boot.ipxe.................. Connection timed out (http:/
					/ipxe.org/4c116035)
					No more network devices

					No bootable device.
				*/

				/*
					Success message in /var/log/vm-console-w4-virtual.log:
					iPXE 1.0.0+git-20190125.36a4c85-5.1 -- Open Source Network Boot Firmware -- http
					://ipxe.org
					Features: DNS HTTP iSCSI NFS TFTP AoE ELF MBOOT PXE bzImage Menu PXEXT

					Press Ctrl-B for the iPXE command line...
					net0: de:ad:be:ef:30:04 using virtio-net on 0000:01:00)
					[Link:up, TX:0 TXE:0 RX:0 RXE:0]
					Configuring (net0 de:ad:be:ef:30:04).................. ok
					net0: 192.168.122.34/255.255.255.0 gw 192.168.122.1
					net0: fe80::dcad:beff:feef:3004/64
					Next server: 192.168.122.3
					Filename: http://boss.local/chain-boot.ipxe
					http://boss.local/chain-boot.ipxe... ok
					chain-boot.ipxe : 47 bytes [script]
					nodes-ipxe/lab/de-ad-be-ef-30-04.ipxe... ok
					/assets/talos-vmlinuz-amd64.xz... ok
					/assets/talos-initramfs-amd64.xz... 64%     ok
				*/

			command := exec.CommandContext(ctx, "ssh",
				"-o", "StrictHostKeyChecking=no",
				"-o", "UserKnownHostsFile=/dev/null",
				fmt.Sprintf("root@%s", ip),
				startCommand,
			)

			result, err := command.CombinedOutput()

			// Check if context was cancelled before processing result (resulting in an expected error)
			select {
			case <-ctx.Done():
				log.Debug("context cancelled, stopping VM creation", "node", node.Name)
				return
			default:
			}

			if !strings.Contains(string(result), "Domain creation completed") {
				log.Error("failed to start", "startcommand", startCommand, "error", err, "hypervisor", ip, "output", string(result))
				time.Sleep(time.Second)
			} else {
				log.Debug("started VM", "startcommand", startCommand, "error", err, "hypervisor", ip, "output", string(result))
				break
			}
		}
	}
}

func ConfigureNode(ctx context.Context, ip string, configFile string, talosContext string, log *slog.Logger) {
	command := exec.CommandContext(ctx, "talosctl",
		"--nodes", ip,
		"apply-config",
		"--insecure",
		"--file", configFile,
	)
	result, err := command.CombinedOutput()
	log.Debug("run result", "startcommand", command, "error", err, "output", string(result))
}

func bootstrapEtcd(ctx context.Context, talosConfig string, ip string, talosContext string, log *slog.Logger) error {
	for {
		command := exec.CommandContext(ctx, "talosctl",
			"--talosconfig", talosConfig,
			"--context", talosContext,
			"--nodes", ip,
			"--endpoints", ip,
			"bootstrap",
		)

		result, err := command.CombinedOutput()
		log.Debug("run result", "command", command, "error", err, "output", string(result))
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !strings.Contains(string(result), "bootstrap is not available yet") {
			log.Error("bootstrap failed", "output", string(result),
				"command", fmt.Sprintf("talosctl --talosconfig %s --context %s --nodes %s --endpoints %s bootstrap",
					talosConfig, talosContext, ip, ip))
			return err
		}

		log.Warn("bootstrap not available yet; retrying", "node", ip)
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func BootstrapEtcd(ctx context.Context, talosConfig string, ip string, talosContext string, k8sContext string, log *slog.Logger) error {
	if err := bootstrapEtcd(ctx, talosConfig, ip, talosContext, log); err != nil {
		return err
	}

	//Wait for port 6443 and then 50000 in case node is restarting and still coming up
	ports := []int{6443, 50000}
	dialer := net.Dialer{Timeout: time.Second}
	for _, port := range ports {
		for {
			conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", ip, port))
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Debug("unable to connect", "target", fmt.Sprintf("%s:%d", ip, port), "error", err.Error())
				if err := waitContext(ctx, time.Second); err != nil {
					return err
				}
			} else {
				conn.Close()
				break
			}
		}
	}

	//Fetch the K8S config
	command := exec.CommandContext(ctx, "talosctl",
		"--talosconfig", talosConfig,
		"--context", talosContext,
		"--nodes", ip,
		"--endpoints", ip,
		"kubeconfig",
		"--force",
		"--force-context-name", k8sContext,
	)
	result, err := command.CombinedOutput()
	log.Debug("run result", "command", command, "error", err, "output", string(result))
	if err != nil {
		log.Error("fetching k8s config failed", "output", string(result))
		return err
	}
	return nil
}

func FinalizeInstall(ctx context.Context, log *slog.Logger) error {
	log.Info("finalizing installation with post-install script")
	command := localScriptCommand(ctx, "bash", "/home/boss/kube/post-install.sh")
	result, err := runLocalScript(ctx, command, log)
	log.Debug("run result", "command", command, "error", err, "output", string(result))
	if err != nil {
		log.Error("failed to run post-install.sh", "output", string(result))
		return err
	}
	return nil
}

func (i *TalosInitializer) watchPods(ctx context.Context, initStatus *InitializerStatus, log *slog.Logger) {
	// Create Kubernetes client using default kubeconfig
	config, err := clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
	if err != nil {
		log.Error("failed to build kubernetes config", "error", err)
		return
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Error("failed to create kubernetes client", "error", err)
		return
	}

	lastNumPods := 0
	lastInitializedPods := 0

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Get all pods across all namespaces
		pods, err := clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		if err != nil {
			log.Error("failed to list pods", "error", err)
			time.Sleep(time.Second)
			continue
		}

		numPods := len(pods.Items)
		initializedPods := 0

		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodRunning {
				initializedPods++
			}
		}

		log.Debug("pod progress", "total", numPods, "running", initializedPods)
		if numPods != lastNumPods || initializedPods != lastInitializedPods {
			initStatus.NumPods = numPods
			initStatus.InitializedPods = initializedPods
			i.sendStatusUpdate(*initStatus)
		}

		lastNumPods = numPods
		lastInitializedPods = initializedPods

		time.Sleep(time.Second)
	}
}
