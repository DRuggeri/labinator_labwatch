package statusinator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sync"

	"github.com/DRuggeri/labwatch/powerman"
	"github.com/DRuggeri/labwatch/switchman"
	"github.com/DRuggeri/labwatch/talosinitializer"
	"github.com/DRuggeri/labwatch/watchers/common"
	"github.com/DRuggeri/labwatch/watchers/openwrt"
	"github.com/jacobsa/go-serial/serial"
)

type Statusinator struct {
	opts    serial.OpenOptions
	port    io.ReadWriteCloser
	filters []*regexp.Regexp
	log     *slog.Logger
	running bool
	mux     *sync.Mutex
}

// Cuts out Talos and port monitoring information to keep payload less than 2048 bytes
type BriefStatus struct {
	Initializer talosinitializer.InitializerStatus `json:"initializer"`
	Power       powerman.PowerStatus               `json:"power"`
	Logs        common.LogStats                    `json:"logs"`
	Switch      switchman.SwitchStatus             `json:"switch"`
	OpenWrt     openwrt.OpenWrtStatus              `json:"openwrt"`
}

func NewStatusinator(port string, filters []string, l *slog.Logger) (*Statusinator, error) {
	opts := serial.OpenOptions{
		PortName:              port,
		BaudRate:              115200,
		DataBits:              8,
		ParityMode:            serial.PARITY_NONE,
		StopBits:              1,
		InterCharacterTimeout: 100,
		MinimumReadSize:       0,
	}

	p, err := serial.Open(opts)
	if err != nil {
		return nil, err
	}

	compiledFilters := []*regexp.Regexp{}
	for _, f := range filters {
		if r, err := regexp.Compile(f); err != nil {
			return nil, fmt.Errorf("failed to compile filter %q: %w", f, err)
		} else {
			compiledFilters = append(compiledFilters, r)
		}
	}

	m := &Statusinator{
		opts:    opts,
		port:    p,
		filters: compiledFilters,
		log:     l.With("operation", "statusinator"),
		mux:     &sync.Mutex{},
	}

	m.send("boss", []byte("ready"))

	return m, nil
}

func (m *Statusinator) Watch(controlContext context.Context, status <-chan common.LabStatus, events <-chan common.LogEvent) {
	m.running = true
	m.log.Info("watching for statuses")
	for {
		select {
		case <-controlContext.Done():
			m.send("boss", []byte("shutdown"))
			m.running = false
			return
		case s, ok := <-status:
			if ok {
				m.log.Debug("received status update")

				// Create a copy of everything to prevent concurrent modification
				briefStatus := BriefStatus{
					Power: powerman.PowerStatus{
						P1: s.Power.P1,
						P2: s.Power.P2,
						P3: s.Power.P3,
						P4: s.Power.P4,
						P5: s.Power.P5,
						P6: s.Power.P6,
						P7: s.Power.P7,
						P8: s.Power.P8,
					},
					Switch: switchman.SwitchStatus{
						Port1: s.Switch.Port1,
						Port2: s.Switch.Port2,
						Port3: s.Switch.Port3,
						Port4: s.Switch.Port4,
						Port5: s.Switch.Port5,
						Port6: s.Switch.Port6,
						Port7: s.Switch.Port7,
						Port8: s.Switch.Port8,
					},
					Logs: common.LogStats{
						NumMessages:          s.Logs.NumMessages,
						NumEmergencyMessages: s.Logs.NumEmergencyMessages,
						NumAlertMessages:     s.Logs.NumAlertMessages,
						NumCriticalMessages:  s.Logs.NumCriticalMessages,
						NumErrorMessages:     s.Logs.NumErrorMessages,
						NumWarnMessages:      s.Logs.NumWarnMessages,
						NumNoticeMessages:    s.Logs.NumNoticeMessages,
						NumInfoMessages:      s.Logs.NumInfoMessages,
						NumDebugMessages:     s.Logs.NumDebugMessages,
						NumDHCPDiscover:      s.Logs.NumDHCPDiscover,
						NumDHCPLeased:        s.Logs.NumDHCPLeased,

						NumDNSQueries:    s.Logs.NumDNSQueries,
						NumDNSLocal:      s.Logs.NumDNSLocal,
						NumDNSRecursions: s.Logs.NumDNSRecursions,
						NumDNSCached:     s.Logs.NumDNSCached,

						NumFirewallWanInDrops:  s.Logs.NumFirewallWanInDrops,
						NumFirewallWanOutDrops: s.Logs.NumFirewallWanOutDrops,
						NumFirewallWanDrops:    s.Logs.NumFirewallWanDrops,
						NumFirewallLanInDrops:  s.Logs.NumFirewallLanInDrops,
						NumFirewallLanOutDrops: s.Logs.NumFirewallLanOutDrops,
						NumFirewallLanDrops:    s.Logs.NumFirewallLanDrops,

						NumPhysicalPXEBoots: s.Logs.NumPhysicalPXEBoots,
						NumVirtualPXEBoots:  s.Logs.NumVirtualPXEBoots,
					},
					Initializer: talosinitializer.InitializerStatus{
						LabName:                s.Initializer.LabName,
						NumHypervisors:         s.Initializer.NumHypervisors,
						InitializedHypervisors: s.Initializer.InitializedHypervisors,
						NumNodes:               s.Initializer.NumNodes,
						InitializedNodes:       s.Initializer.InitializedNodes,
						NumPods:                s.Initializer.NumPods,
						InitializedPods:        s.Initializer.InitializedPods,
						CurrentStep:            s.Initializer.CurrentStep,
						Failed:                 s.Initializer.Failed,
					},
					OpenWrt: openwrt.OpenWrtStatus{
						NumLanIn:  s.OpenWrt.NumLanIn,
						NumLanOut: s.OpenWrt.NumLanOut,
						NumWanIn:  s.OpenWrt.NumWanIn,
						NumWanOut: s.OpenWrt.NumWanOut,
					},
				}

				// Ignore the maps
				/*
					for k, v := range s.Logs.DHCPServed {
						briefStatus.Logs.DHCPServed[k] = v
					}
					for k, v := range s.Logs.ChainServed {
						briefStatus.Logs.ChainServed[k] = v
					}
					for k, v := range s.Logs.IPXEServed {
						briefStatus.Logs.IPXEServed[k] = v
					}
					for k, v := range s.Logs.AssetsServed {
						briefStatus.Logs.AssetsServed[k] = v
					}
					for k, v := range s.Initializer.TimeSpent {
						briefStatus.Initializer.TimeSpent[k] = v
					}
				*/

				b, err := json.Marshal(briefStatus)
				if err != nil {
					m.log.Error("failed to marshal to JSON", "error", err)
					return
				}
				if len(b) > 2048 {
					m.log.Warn("payload too large", "size", len(b))
				}
				m.send("status", b)
			} else {
				m.log.Error("error encountered reading log stats")
			}
		case e, ok := <-events:
			if ok {
				//m.log.Debug("received log event")
				// Apply filters
				for _, f := range m.filters {
					if f.MatchString(e.Message) {
						continue
					}
				}

				if e.Attributes == nil {
					e.Attributes = make(map[string]string)
				}
				payload := fmt.Sprintf("%s [%s] %s: %s", e.Node, e.Level, e.Service, e.Message)
				if len(payload) > 80 {
					payload = payload[:80]
				}
				m.send("log", []byte(payload))
			} else {
				m.log.Error("error encountered reading events")
			}
		}
	}
}

func (m *Statusinator) Running() bool {
	return m.running
}

func (m *Statusinator) send(t string, payload []byte) {
	m.mux.Lock()
	defer m.mux.Unlock()

	b := []byte(t)
	b = append(b, ':')
	b = append(b, payload...)
	b = append(b, '\n')

	_, err := m.port.Write(b)
	if err != nil {
		m.port.Close()
		p, oerr := serial.Open(m.opts)
		if oerr != nil {
			m.log.Warn("error writing to port - failed to reopen", "error", err, "openError", oerr)
			return
		}
		m.log.Warn("error writing to port - reopened", "error", err)
		m.port = p
	}
}
