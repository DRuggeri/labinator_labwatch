package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DRuggeri/labwatch/handlers/browserhandler"
	"github.com/DRuggeri/labwatch/handlers/eventhandler"
	"github.com/DRuggeri/labwatch/handlers/loadstathandler"
	"github.com/DRuggeri/labwatch/handlers/reliabilitytesthandler"
	"github.com/DRuggeri/labwatch/handlers/scalerhandler"
	"github.com/DRuggeri/labwatch/handlers/statushandler"
	"github.com/DRuggeri/labwatch/lablinkmanager"
	"github.com/DRuggeri/labwatch/labnodestatus"
	"github.com/DRuggeri/labwatch/powerman"
	"github.com/DRuggeri/labwatch/routerman"
	"github.com/DRuggeri/labwatch/statusinator"
	"github.com/DRuggeri/labwatch/switchman"
	"github.com/DRuggeri/labwatch/talosinitializer"
	"github.com/DRuggeri/labwatch/watchers/callbacks"
	"github.com/DRuggeri/labwatch/watchers/common"
	"github.com/DRuggeri/labwatch/watchers/kubernetes"
	"github.com/DRuggeri/labwatch/watchers/openwrt"
	"github.com/DRuggeri/labwatch/watchers/otelfile"
	"github.com/DRuggeri/labwatch/watchers/port"
	"github.com/DRuggeri/labwatch/watchers/talos"
	"github.com/DRuggeri/labwatch/wledmanager"
	"github.com/DRuggeri/labwatch/wm"
	"github.com/alecthomas/kingpin/v2"
	"gopkg.in/yaml.v3"

	_ "net/http/pprof"
)

//go:embed all:site
var siteFS embed.FS

var (
	Version  = "testing"
	logLevel = kingpin.Flag("log-level", "Log Level (one of debug|info|warn|error)").Short('l').Envar("LABWATCH_LOGLEVEL").String()
	config   = kingpin.Flag("config", "Configuration file path").Short('c').Envar("LABWATCH_CONFIG").ExistingFile()
)

type LabwatchConfig struct {
	LokiAddress         string                         `yaml:"loki-address"`
	LokiQuery           string                         `yaml:"loki-query"`
	LogPath             string                         `yaml:"log-path"`
	LogTrace            bool                           `yaml:"log-trace"`
	LogFilters          []string                       `yaml:"log-filters"`
	TalosScenarioConfig string                         `yaml:"talos-scenario-config"`
	TalosScenariosDir   string                         `yaml:"talos-scenarios-directory"`
	PowerManagerPort    string                         `yaml:"powermanager-port"`
	StatusinatorPort    string                         `yaml:"statusinator-port"`
	StatusLogFilters    []string                       `yaml:"status-log-filters"`
	SwitchBaseURL       string                         `yaml:"switch-base-url"`
	SwitchUsername      string                         `yaml:"switch-username"`
	SwitchPassword      string                         `yaml:"switch-password"`
	RouterConfig        routerman.Config               `yaml:"router-config"`
	RouterMetricsURL    string                         `yaml:"router-metrics-url"`
	NetbootFolder       string                         `yaml:"netboot-folder"`
	NetbootLink         string                         `yaml:"netboot-link"`
	PortWatchTrace      bool                           `yaml:"port-watch-trace"`
	PodWatchNamespace   string                         `yaml:"pod-watch-namespace"`
	DocDir              string                         `yaml:"doc-dir"`
	ReliabilityTest     *reliabilitytesthandler.Config `yaml:"reliability-test"`
	WledPort            string                         `yaml:"wled-port"`
	WledBaudRate        uint                           `yaml:"wled-baud-rate"`
}

func main() {
	kingpin.Version(Version)
	kingpin.HelpFlag.Short('h')
	kingpin.Parse()

	activeLab := ""
	activeLabMutex := &sync.Mutex{}

	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	switch *logLevel {
	case "error":
		opts.Level = slog.LevelError
	case "warn":
		opts.Level = slog.LevelWarn
	case "info":
		opts.Level = slog.LevelInfo
	case "debug":
		opts.Level = slog.LevelDebug
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, opts)).With("operation", "main")
	log.Info("starting up labwatch", "version", Version)

	cfg := LabwatchConfig{
		LokiAddress:      "boss.local:3100",
		LokiQuery:        `{ host_name =~ ".+" } | json`,
		LogPath:          "/var/log/tmplog/otelcol.jsonl",
		LogTrace:         false,
		PowerManagerPort: "/dev/serial/by-id/usb-FTDI_FT232R_USB_UART_A50285BI-if00-port0",
		StatusinatorPort: "/dev/serial/by-id/usb-Espressif_USB_JTAG_serial_debug_unit_98:3D:AE:E9:29:08-if00",
		RouterConfig: routerman.Config{
			BaseURL:       "https://192.168.122.1",
			Username:      "root",
			Password:      "wally",
			WifiDevice:    "radio0",
			WifiInterface: "wifi0",
		},
		RouterMetricsURL:    "http://192.168.122.1:9100/metrics",
		SwitchBaseURL:       "http://192.168.122.2",
		SwitchUsername:      "admin",
		SwitchPassword:      "admin",
		NetbootFolder:       "/var/www/html/nodes-ipxe/",
		NetbootLink:         "lab",
		TalosScenarioConfig: "/home/boss/talos/scenarios/configs.yaml",
		TalosScenariosDir:   "/home/boss/talos/scenarios",
		PortWatchTrace:      false,
		PodWatchNamespace:   "",
		DocDir:              "/var/www/html",
		ReliabilityTest: &reliabilitytesthandler.Config{
			BaseURL:      "http://boss.local:8080",
			TestInterval: 5,
			Timeouts: map[string]int{
				"init":                30,
				"secret gen":          150,
				"disk wipe":           235,
				"powerup":             60,
				"booting-hypervisors": 245,
				"booting-nodes":       235,
				"bootstrapping":       155,
				"finalizing":          255,
				"starting":            156,
			},
		},
	}

	if *config != "" {
		d, err := os.ReadFile(*config)
		if err != nil {
			log.Error("failed to read provided config file", "error", err.Error())
			os.Exit(1)
		}
		err = yaml.Unmarshal(d, &cfg)
		if err != nil {
			log.Error("failed to parse provided config file", "error", err.Error())
			os.Exit(1)
		}
	}

	mainCtx, propagateShutdown := context.WithCancel(context.Background())

	var initializerCtx context.Context
	var initializerCancel context.CancelFunc
	var initializerDone chan struct{}
	var initializerMutex sync.Mutex
	initializer, err := talosinitializer.NewTalosInitializer(cfg.TalosScenarioConfig, cfg.TalosScenariosDir, "koob", log)
	if err != nil {
		log.Error("failed to create the Talos initializer", "error", err.Error())
		os.Exit(1)
	}

	pMan, err := powerman.NewPowerManager(cfg.PowerManagerPort, log)
	if err != nil {
		log.Error("failed to create the power manager", "error", err.Error())
		os.Exit(1)
	}

	rMan, err := routerman.NewRouterManager(cfg.RouterConfig, log)
	if err != nil {
		log.Error("failed to create the router manager", "error", err.Error())
		os.Exit(1)
	}

	sMan, err := switchman.NewSwitchManager(cfg.SwitchBaseURL, cfg.SwitchUsername, cfg.SwitchPassword, log)
	if err != nil {
		log.Error("failed to create the switch manager", "error", err.Error())
		os.Exit(1)
	}

	wledManager, err := wledmanager.NewWLEDManager(cfg.WledPort, cfg.WledBaudRate, false, log)
	if err != nil {
		log.Error("failed to initialize WLED manager", "error", err)
		return
	}

	statinator, err := statusinator.NewStatusinator(cfg.StatusinatorPort, cfg.StatusLogFilters, log)
	if err != nil {
		log.Error("failed to create the statusinator", "error", err.Error())
		os.Exit(1)
	}

	// Create status and event handlers
	statusWatcher, statusHandler, err := statushandler.NewStatusWatcher(mainCtx, log)
	if err != nil {
		log.Error("failed to create status handlers", "error", err.Error())
		os.Exit(1)
	}

	eventReceiveHandler, eventSendHandler, err := eventhandler.NewEventWatcher(mainCtx, log)
	if err != nil {
		log.Error("failed to create event handlers", "error", err.Error())
		os.Exit(1)
	}

	// Set up statusinator with the handlers
	statusinatorStatusChan := make(chan common.LabStatus, 2)
	statusWatcher.AddClient("statusinator", statusinatorStatusChan)
	statusinatorEventChan := make(chan common.LogEvent, 5)
	eventReceiveHandler.AddClient("statusinator", statusinatorEventChan)
	go statinator.Watch(mainCtx, statusinatorStatusChan, statusinatorEventChan)

	loadWatcher, loadStatSendHandler, err := loadstathandler.NewStatHandlers(mainCtx, log)
	if err != nil {
		log.Error("failed to create load stat handlers", "error", err.Error())
		os.Exit(1)
	}

	wMan := wm.NewWindowsManager(mainCtx, log)
	if err != nil {
		log.Error("failed to create the windows manager", "error", err.Error())
		os.Exit(1)
	}

	cbWatcher, _ := callbacks.NewCallbackWatcher(mainCtx, log)

	watcherCancel, err := startWatchers(mainCtx, cfg, activeLab, pMan, sMan, wledManager, cbWatcher, nil, initializer, statusWatcher, eventReceiveHandler, log)
	if err != nil {
		log.Error("failed to start watchers", "error", err.Error())
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.Handle("/power", pMan)
	mux.Handle("/router/", rMan)
	mux.Handle("/switch", sMan)
	mux.Handle("/wled", wledManager)
	mux.Handle("/callbacks", cbWatcher)

	reliabilityHandler, err := reliabilitytesthandler.NewReliabilityTestHandler(cfg.ReliabilityTest, log)
	if err != nil {
		log.Error("failed to create reliability test handler", "error", err)
		os.Exit(1)
	}

	// Set up reliability test handler with status updates
	reliabilityStatusChan := make(chan common.LabStatus, 2)
	statusWatcher.AddClient("reliabilitytest", reliabilityStatusChan)
	go reliabilityHandler.Watch(mainCtx, reliabilityStatusChan)

	mux.Handle("/reliabilitytest", reliabilityHandler)

	scalerHandler, err := scalerhandler.NewScalerHandler("", cfg.PodWatchNamespace, log)
	if err != nil {
		log.Error("failed to create scaler handler", "error", err)
		os.Exit(1)
	}
	mux.Handle("/scale", scalerHandler)

	resetWatchers := func() {
		log.Info("resetting watchers")
		watcherCancel()
		cbWatcher.Reset()
		statusWatcher.ResetStatus()
		loadWatcher.Reset()
		watcherCancel, err = startWatchers(mainCtx, cfg, activeLab, pMan, sMan, wledManager, cbWatcher, initializer, initializer, statusWatcher, eventReceiveHandler, log)
		if err != nil {
			log.Error("failed to restart watchers", "error", err.Error())
			os.Exit(1)
		}
	}

	mux.HandleFunc("/resetwatchers", func(w http.ResponseWriter, r *http.Request) {
		resetWatchers()
	})

	mux.HandleFunc("/getlab", func(w http.ResponseWriter, r *http.Request) {
		activeLabMutex.Lock()
		lab := activeLab
		activeLabMutex.Unlock()
		w.Write([]byte(lab))
	})

	mux.HandleFunc("/lastlab", func(w http.ResponseWriter, r *http.Request) {
		lastLab := initializer.GetLastLab()
		if lastLab == "" {
			log.Error("failed to get last lab")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(lastLab))
	})

	mux.HandleFunc("/setlab", func(w http.ResponseWriter, r *http.Request) {
		adopt := false
		defer func() {
			if err := recover(); err != nil { //catch
				log.Error("failed setting lab", "error", err, "stack", debug.Stack())
			}
		}()

		lab := strings.ToLower(r.URL.Query().Get("lab"))
		if _, err := os.Stat(filepath.Join(cfg.NetbootFolder, lab)); err != nil {
			log.Info("requested lab not defined", "lab", lab)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if adopt = r.URL.Query().Get("adopt") == "true"; adopt {
			lab = initializer.GetLastLab()
			log.Info("adopting running lab", "lab", lab)
		}

		if lab == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		endpoints, err := initializer.GetWatchEndpoints(lab)
		if err != nil {
			log.Info("could not get endpoints", "lab", lab, "error", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(endpoints) == 0 {
			log.Error("could not find endpoints for lab", "lab", lab)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		activeLabMutex.Lock()
		activeLab = lab
		activeLabMutex.Unlock()

		// Check if we are just "adopting" an already running lab
		if adopt {
			resetWatchers()
			w.WriteHeader(http.StatusOK)
			return
		}

		// Already running a lab? Bail on it
		initializerMutex.Lock()
		if initializerCancel != nil {
			initializerCancel()
			if initializerDone != nil {
				log.Debug("waiting for previous initializer to terminate")
				<-initializerDone
				log.Debug("previous initializer terminated")
			}
		}

		log.Info("configuring lab", "lab", activeLab, "numWatchEndpoints", len(endpoints))
		labMan := lablinkmanager.NewLinkManager(cfg.NetbootFolder, cfg.NetbootLink, activeLab)
		labMan.EnableLab()

		// Ensure boxes are down
		pMan.TurnOff(powerman.PALL)
		// Wait for all to be off
		for {
			if pMan.PortIsOff(powerman.PALL) {
				break
			}
			time.Sleep(time.Millisecond * 100)
		}

		// ... and network is up
		sMan.TurnOn(switchman.NODES_SWITCH_PORTS...)
		for _, port := range switchman.NODES_SWITCH_PORTS {
			for {
				if sMan.PortIsOn(port) {
					break
				}
				time.Sleep(time.Millisecond * 100)
			}
		}

		resetWatchers()

		// Reset the initialization state and inform clients
		updatedStatus := statusWatcher.GetCurrentStatus()
		updatedStatus.Initializer = talosinitializer.InitializerStatus{}
		statusWatcher.UpdateStatus(updatedStatus)

		initializerCtx, initializerCancel = context.WithCancel(mainCtx)
		initializerDone = make(chan struct{})
		go func() {
			defer close(initializerDone)
			initializer.Initialize(initializerCtx, lab, labMan, pMan)
		}()
		initializerMutex.Unlock()
	})

	mux.HandleFunc("/stoplab", func(w http.ResponseWriter, r *http.Request) {
		// Already running a lab? Bail on it
		initializerMutex.Lock()
		if initializerCancel != nil {
			initializerCancel()
			if initializerDone != nil {
				log.Debug("waiting for previous initializer to terminate")
				<-initializerDone
				log.Debug("previous initializer terminated")
			}
		}
		initializerMutex.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/system", func(w http.ResponseWriter, r *http.Request) {
		action := strings.ToLower(r.URL.Query().Get("action"))
		var args []string
		switch action {
		case "shutdown":
			args = []string{"/usr/bin/sudo", "/usr/sbin/poweroff"}
		case "restart":
			args = []string{"/usr/bin/sudo", "/usr/sbin/reboot"}
		default:
			log.Info("invalid system action requested", "action", action)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		log.Info("performing system action", "action", action)
		// Kill the boxen
		pMan.TurnOff(powerman.P1)
		pMan.TurnOff(powerman.P2)
		pMan.TurnOff(powerman.P3)
		pMan.TurnOff(powerman.P4)
		pMan.TurnOff(powerman.P5)
		pMan.TurnOff(powerman.P6)
		sMan.TurnOn(switchman.SPALL)

		// Do the needy to this box
		out, err := exec.Command(args[0], args[1:]...).Output()
		log.Debug("system command run", "output", string(out), "error", err)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(err.Error()))
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.Handle("/status", statusHandler)
	mux.Handle("/events", eventSendHandler)

	browserHandler, _ := browserhandler.NewBrowserHandler(log)
	mux.HandleFunc("/navigate", func(w http.ResponseWriter, r *http.Request) {
		wMan.Kill(wm.WMScreenRight)
		browserHandler.ServeHTTP(w, r)
	})

	mux.HandleFunc("/launch", func(w http.ResponseWriter, r *http.Request) {
		command := strings.ToLower(r.URL.Query().Get("command"))
		var cmd *exec.Cmd

		switch command {
		case "htop":
			cmd = exec.Command("lxterminal", "--command", `htop`)
		case "top":
			cmd = exec.Command("lxterminal", "--command", `top -d 1`)
		case "journal":
			cmd = exec.Command("lxterminal", "--command", `journalctl -q -f`)
		case "apache":
			cmd = exec.Command("lxterminal", "--command", `tail -F /var/log/apache2/other_vhosts_access.log`)
		case "tcpdump":
			cmd = exec.Command("lxterminal", "--command", `sudo /usr/bin/tcpdump -n`)
		case "loki":
			cmd = exec.Command("lxterminal", "--command", `bash -c 'LOKI_ADDR=https://boss.local:3100 logcli-linux-amd64 query --output=jsonl -f "{ host_name =~ \".+\" } | json "'`)
		case "vnc":
			node, _ := strconv.Atoi(r.URL.Query().Get("node"))
			vm, _ := strconv.Atoi(r.URL.Query().Get("vm"))
			if node < 1 || node > 6 || vm < 1 || vm > 9 {
				log.Info("bunk node and vm provided", "node", node, "vm", vm)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cmd = exec.Command("xtightvncviewer", fmt.Sprintf("node%d.local::590%d", node, vm))
		default:
			log.Info("request command not defined", "command", command)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := wMan.StartWindow(r.Context(), cmd, wm.WMScreenRight); err != nil {
			log.Error("failed to launch window", "command", command, "error", err)
			http.Error(w, "failed to launch window", http.StatusInternalServerError)
		}
	})

	mux.Handle("/loadstats", loadWatcher)
	mux.Handle("/loadinfo", loadStatSendHandler)

	mux.HandleFunc("/scenarios", func(w http.ResponseWriter, r *http.Request) {
		input, err := os.ReadFile(cfg.TalosScenarioConfig)
		if err != nil {
			log.Error("failed to read scenario config file", "error", err.Error())
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var data interface{}
		yaml.Unmarshal(input, &data)

		var scenarioName string
		if r.URL.Query().Get("current") == "true" {
			// We'll default to the current running lab, but fall back
			// to the last lab if none is currently running
			if activeLab != "" {
				activeLabMutex.Lock()
				scenarioName = activeLab
				activeLabMutex.Unlock()
			} else {
				scenarioName = initializer.GetLastLab()
			}

		}

		if r.URL.Query().Get("last") == "true" {
			scenarioName = initializer.GetLastLab()
		}

		if tmp := r.URL.Query().Get("name"); tmp != "" {
			scenarioName = tmp
		}

		if scenarioName != "" {
			tmp, ok := data.(map[string]interface{})
			if !ok {
				log.Info("could not parse scenario config file")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if tmp2, ok := tmp[scenarioName]; ok {
				data = tmp2
			} else {
				log.Info("requested scenario not found", "name", scenarioName)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		b, _ := json.Marshal(data)
		w.WriteHeader(http.StatusOK)
		w.Write(b)
	})

	// Serve static HTML files from the configured directory
	htmlFileServer := http.FileServer(http.Dir(cfg.DocDir))
	mux.Handle("/html/", http.StripPrefix("/html/", htmlFileServer))

	fsys, err := fs.Sub(siteFS, "site")
	if err != nil {
		log.Error("failed to set up site", "error", err.Error())
		os.Exit(1)
	}

	victoryGifs := []string{}
	if entries, err := fs.ReadDir(fsys, "assets/victory"); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				victoryGifs = append(victoryGifs, "assets/victory/"+entry.Name())
			}
		}
	} else {
		log.Error("failed to read victory gifs directory", "error", err.Error())
	}
	mux.HandleFunc("/random-victory-gif", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, victoryGifs[rand.Intn(len(victoryGifs))], http.StatusFound)
	})

	fileServer := http.FileServer(http.FS(fsys))
	mux.Handle("/", fileServer)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	go func() {
		sig := <-sigChan
		sigName := "ARG"
		switch sig {
		case syscall.SIGTERM:
			sigName = "SIGTERM"
		case syscall.SIGHUP:
			sigName = "SIGHUP"
		case syscall.SIGINT:
			sigName = "SIGINT"
		}
		log.Info("received shutdown signal", "signal", sigName)
		propagateShutdown()
		abortTime := time.Now().Add(time.Second * 5)
		for statinator.Running() && time.Now().Before(abortTime) {
			time.Sleep(time.Millisecond * 100)
		}
		os.Exit(0)
	}()

	// All set - turn off the lights to the nodes
	_, err = wledManager.SetSegmentToPreset(true, "off", "node1", "node2", "node3", "node4", "node5", "node6", "ignore")
	if err != nil {
		log.With("operation", "main", "error", err.Error()).Info("failed to turn off lights")
	}
	// ...and set the lights on our status managers to solid white
	_, err = wledManager.SetSegment(true, "solid", nil, nil, [][]int{{0, 0, 0, 255}}, "leftmonitor", "rightmonitor", "statusinator")
	if err != nil {
		log.With("operation", "main", "error", err.Error()).Info("failed to set controller lights to solid white")
	}

	err = http.ListenAndServe(":8080", mux)
	log.With("operation", "main", "error", err.Error()).Info("shutting down")
}

func startWatchers(ctx context.Context, cfg LabwatchConfig, lab string, pMan *powerman.PowerManager, sMan *switchman.SwitchManager, wMan *wledmanager.WLEDManager, cbWatcher *callbacks.CallbackWatcher, initializer, scenarioSource *talosinitializer.TalosInitializer, statusReceiveHandler *statushandler.StatusWatcher, eventReceiveHandler *eventhandler.EventReceiveHandler, log *slog.Logger) (context.CancelFunc, error) {
	log = log.With("operation", "startWatchers")

	var err error
	var portBroadcast chan<- port.PortStatus
	var cbBroadcast chan<- callbacks.CallbackStatus
	var iInfo <-chan talosinitializer.InitializerStatus
	var cbStatus <-chan callbacks.CallbackStatus
	endpoints := []string{}

	scenario := lab
	if scenario == "" {
		scenario = scenarioSource.GetLastLab()
	}
	scenarioConfig := talosinitializer.ScenarioConfig{}
	if scenario != "" {
		scenarioConfig, err = scenarioSource.GetScenarioConfig(scenario)
		if err != nil {
			if lab != "" {
				return nil, err
			}
			log.Warn("cannot load last scenario for lab view", "scenario", scenario, "error", err)
			scenario = ""
		}
	}
	projection, err := newLabProjection(scenario, scenarioConfig)
	if err != nil {
		if lab != "" {
			return nil, fmt.Errorf("building lab view: %w", err)
		}
		log.Warn("cannot build lab view for last scenario", "scenario", scenario, "error", err)
		projection, err = newLabProjection("", talosinitializer.ScenarioConfig{})
		if err != nil {
			return nil, err
		}
	}

	if cbWatcher != nil {
		cbStatus = cbWatcher.GetStatusUpdateChan()
		if initializer != nil {
			cbBroadcast = initializer.GetCBChan()
		}
	}
	if initializer != nil {
		portBroadcast = initializer.GetPortChan()
		iInfo = initializer.GetStatusUpdateChan()
		endpoints, err = initializer.GetWatchEndpoints(lab)
		if err != nil {
			return nil, err
		}
	}

	log.Debug("starting watchers", "endpoints", endpoints, "portchan", portBroadcast != nil)
	ctx, cancel := context.WithCancel(ctx)

	tInfo := make(chan map[string]talos.NodeStatus)
	/*
		if lab != "" {
			names, err := initializer.GetTalosNodeNames(lab)
			if err != nil {
				cancel()
				return nil, err
			}
			tWatcher, err := talos.NewTalosWatcher(ctx, cfg.TalosConfigFile, lab, names, log)
			if err != nil {
				cancel()
				return nil, err
			}
			go tWatcher.Watch(ctx, tInfo)
		}
	*/

	// lWatcher, err := loki.NewLokiWatcher(ctx, cfg.LokiAddress, cfg.LokiQuery, cfg.LokiTrace, log)
	lWatcher, err := otelfile.NewOtelFileWatcher(ctx, cfg.LogPath, cfg.LogTrace, cfg.LogFilters, log)
	if err != nil {
		cancel()
		return nil, err
	}
	events := make(chan common.LogEvent, 1000) // Large buffer for bursts of events
	stats := make(chan common.LogStats, 5)
	go lWatcher.Watch(ctx, events, stats)

	pInfo := make(chan powerman.PowerStatus)
	go pMan.Watch(ctx, pInfo)

	sInfo := make(chan switchman.SwitchStatus)
	go sMan.Watch(ctx, sInfo)

	rWatcher, err := openwrt.NewOpenWrtWatcher(ctx, cfg.RouterMetricsURL, log)
	if err != nil {
		cancel()
		return nil, err
	}
	rInfo := make(chan openwrt.OpenWrtStatus)
	go rWatcher.Watch(ctx, rInfo)

	wInfo := make(chan labnodestatus.LabNodeStatus, 9)
	go wMan.Watch(ctx, wInfo)
	// If we're launching a lab, set initial status of our "control" nodes at the top of Labinatorr
	wInfo <- labnodestatus.LabNodeStatus{
		LeftMonitor:  labnodestatus.LabNodeStatePreparing,
		RightMonitor: labnodestatus.LabNodeStatePreparing,
		Statusinator: labnodestatus.LabNodeStatePreparing,
		Node1:        labnodestatus.LabNodeStatePreparing,
		Node2:        labnodestatus.LabNodeStatePreparing,
		Node3:        labnodestatus.LabNodeStatePreparing,
		Node4:        labnodestatus.LabNodeStatePreparing,
		Node5:        labnodestatus.LabNodeStatePreparing,
		Node6:        labnodestatus.LabNodeStatePreparing,
	}

	portWatcher, err := port.NewPortWatcher(ctx, endpoints, cfg.PortWatchTrace, log)
	if err != nil {
		cancel()
		return nil, err
	}
	portInfo := make(chan port.PortStatus)
	go portWatcher.Watch(ctx, portInfo)

	kubeInfo := make(chan kubernetes.KubeStatus)
	kubeWatcher, err := kubernetes.NewKubeWatcher("", cfg.PodWatchNamespace, log)
	if err != nil {
		cancel()
		return nil, err
	}
	go kubeWatcher.Watch(ctx, kubeInfo)

	log = log.With("operation", "watchloop")

	initialStatus := statusReceiveHandler.GetCurrentStatus()
	initialStatus.LabView = projection.view
	statusReceiveHandler.UpdateStatus(initialStatus)

	// Dedicated event processing for high-throughput event handling
	go func() {
		eventBatch := make([]common.LogEvent, 0, 100) // Reuse slice to reduce allocations

		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-events:
				if !ok {
					log.Error("error encountered reading events")
					continue
				}

				// Reset batch and add first event
				eventBatch = eventBatch[:0]
				eventBatch = append(eventBatch, e)

				// Drain additional events if available (non-blocking)
			DrainEvents:
				for len(eventBatch) < 100 {
					select {
					case additionalEvent, ok := <-events:
						if ok {
							eventBatch = append(eventBatch, additionalEvent)
						} else {
							break DrainEvents
						}
					default:
						break DrainEvents
					}
				}

				// Broadcast all events in the batch
				for _, event := range eventBatch {
					eventReceiveHandler.BroadcastEvent(event)
				}
			}
		}
	}()

	// Main status update loop
	statusLoopDone := make(chan struct{})
	go func() {
		defer close(statusLoopDone)
		for {
			broadcastStatusUpdate := false
			var updatedStatus common.LabStatus
			select {
			case <-ctx.Done():
				return
			case i, ok := <-iInfo:
				if ok {
					updatedStatus = statusReceiveHandler.GetCurrentStatus()

					// It's possible lab node state has changed - send that along
					select {
					case wInfo <- i.LabNodeStatus:
					default:
						log.Error("not broadcasting node status update to wled manager - channel is full")
					}

					updatedStatus.Initializer = i
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading initializer status")
				}
			case t, ok := <-tInfo:
				if ok {
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					// Create a deep copy of the Talos map to avoid concurrent access
					talosCopy := make(map[string]talos.NodeStatus, len(t))
					for key, value := range t {
						talosCopy[key] = value
					}
					updatedStatus.Talos = talosCopy
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading talos states")
				}
			case p, ok := <-pInfo:
				if ok {
					projection.updatePower(p)
					updatedStatus = statusReceiveHandler.GetCurrentStatus()

					// Power changed - ensure node status matches ("" is unknown state, which is ignored)
					nodeStatus := labnodestatus.LabNodeStatus{}
					if updatedStatus.Power.P1 != p.P1 {
						if p.P1 {
							nodeStatus.Node1 = labnodestatus.LabNodeStateBooting
						} else {
							nodeStatus.Node1 = labnodestatus.LabNodeStateOff
						}
					}
					if updatedStatus.Power.P2 != p.P2 {
						if p.P2 {
							nodeStatus.Node2 = labnodestatus.LabNodeStateBooting
						} else {
							nodeStatus.Node2 = labnodestatus.LabNodeStateOff
						}
					}
					if updatedStatus.Power.P3 != p.P3 {
						if p.P3 {
							nodeStatus.Node3 = labnodestatus.LabNodeStateBooting
						} else {
							nodeStatus.Node3 = labnodestatus.LabNodeStateOff
						}
					}
					if updatedStatus.Power.P4 != p.P4 {
						if p.P4 {
							nodeStatus.Node4 = labnodestatus.LabNodeStateBooting
						} else {
							nodeStatus.Node4 = labnodestatus.LabNodeStateOff
						}
					}
					if updatedStatus.Power.P5 != p.P5 {
						if p.P5 {
							nodeStatus.Node5 = labnodestatus.LabNodeStateBooting
						} else {
							nodeStatus.Node5 = labnodestatus.LabNodeStateOff
						}
					}
					if updatedStatus.Power.P6 != p.P6 {
						if p.P6 {
							nodeStatus.Node6 = labnodestatus.LabNodeStateBooting
						} else {
							nodeStatus.Node6 = labnodestatus.LabNodeStateOff
						}
					}
					select {
					case wInfo <- nodeStatus:
					default:
						log.Error("not broadcasting node status update to wled manager - channel is full")
					}
					updatedStatus.Power = p
					updatedStatus.NodeStatus = nodeStatus
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading power status")
				}
			case s, ok := <-sInfo:
				if ok {
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					updatedStatus.Switch = s
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading switch status")
				}
			case r, ok := <-rInfo:
				if ok {
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					updatedStatus.OpenWrt = r
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading router statuses")
				}
			case k, ok := <-kubeInfo:
				if ok {
					projection.updateKubernetes(k)
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					updatedStatus.Kubernetes = k
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading kubernetes pod status")
				}
			case c, ok := <-cbStatus:
				if ok {
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					updatedStatus.Callbacks = c
					broadcastStatusUpdate = true
					if cbBroadcast != nil {
						if len(cbBroadcast) == cap(cbBroadcast) {
							log.Error("not broadcasting callback update - channel is full", "len", len(cbBroadcast), "cap", cap(cbBroadcast))
						} else {
							log.Debug("broadcasting callback info")
							cbBroadcast <- c
							log.Debug("broadcast done")
						}

					}
				} else {
					log.Error("error encountered reading callback states")
				}
			case p, ok := <-portInfo:
				if ok {
					projection.updatePorts(p)
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					updatedStatus.Ports = p
					broadcastStatusUpdate = true
					if portBroadcast != nil {
						if len(portBroadcast) == cap(portBroadcast) {
							log.Error("not broadcasting port update - channel is full", "len", len(portBroadcast), "cap", cap(portBroadcast))
						} else {
							log.Debug("broadcasting port info")
							portBroadcast <- p
							log.Debug("broadcast done")
						}
					}
				} else {
					log.Error("error encountered reading port states")
				}
			case s, ok := <-stats:
				if ok {
					projection.updateLogs(s)
					updatedStatus = statusReceiveHandler.GetCurrentStatus()
					updatedStatus.Logs = s
					broadcastStatusUpdate = true
				} else {
					log.Error("error encountered reading log stats")
				}
			}

			if broadcastStatusUpdate {
				updatedStatus.LabView = projection.view
				statusReceiveHandler.UpdateStatus(updatedStatus)
			}
		}
	}()
	log.Info("watchers started", "iInfo", iInfo)

	return func() {
		cancel()
		<-statusLoopDone
	}, nil
}
