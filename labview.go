package main

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/DRuggeri/labwatch/labnodestatus"
	"github.com/DRuggeri/labwatch/powerman"
	"github.com/DRuggeri/labwatch/talosinitializer"
	"github.com/DRuggeri/labwatch/watchers/common"
	"github.com/DRuggeri/labwatch/watchers/kubernetes"
	"github.com/DRuggeri/labwatch/watchers/port"
)

type bootCounts struct {
	dhcp, chain, ipxe, assets int
}

type labProjection struct {
	view     labnodestatus.LabView
	byName   map[string]int
	baseline []bootCounts
	last     []bootCounts
	lastPort []string
}

func newLabProjection(scenario string, config talosinitializer.ScenarioConfig) (*labProjection, error) {
	p := &labProjection{
		view: labnodestatus.LabView{
			Scenario: scenario,
			Slots:    make([]labnodestatus.LabSlot, 6),
			Nodes:    []labnodestatus.NodeView{},
		},
		byName: make(map[string]int),
	}
	slots := make(map[string]bool)
	for i := range p.view.Slots {
		name := fmt.Sprintf("node%d", i+1)
		p.view.Slots[i] = labnodestatus.LabSlot{Name: name, Power: "unknown"}
		slots[name] = true
	}

	hypervisors := make(map[string]talosinitializer.NodeConfig)
	names := make([]string, 0, len(config.Nodes))
	for key, node := range config.Nodes {
		names = append(names, key)
		if node.Type == "hypervisor" {
			if node.IP == "" {
				return nil, fmt.Errorf("hypervisor %q has no IP", key)
			}
			if _, exists := hypervisors[node.IP]; exists {
				return nil, fmt.Errorf("duplicate hypervisor IP %q", node.IP)
			}
			node.Name = key
			hypervisors[node.IP] = node
		}
	}
	sort.Strings(names)
	ips := make(map[string]string)
	for _, name := range names {
		node := config.Nodes[name]
		if node.IP == "" {
			return nil, fmt.Errorf("node %q has no IP", name)
		}
		if previous, exists := ips[node.IP]; exists {
			return nil, fmt.Errorf("nodes %q and %q share IP %q", previous, name, node.IP)
		}
		ips[node.IP] = name
		slot, parent := node.NodeName, ""
		switch node.Type {
		case "physical", "hypervisor":
		case "virtual":
			hypervisor, ok := hypervisors[node.Hypervisor.IP]
			if !ok {
				return nil, fmt.Errorf("node %q references unknown hypervisor IP %q", name, node.Hypervisor.IP)
			}
			slot, parent = hypervisor.NodeName, hypervisor.Name
		default:
			return nil, fmt.Errorf("node %q has unknown type %q", name, node.Type)
		}
		if !slots[slot] {
			return nil, fmt.Errorf("node %q references unknown physical slot %q", name, slot)
		}
		p.byName[name] = len(p.view.Nodes)
		p.view.Nodes = append(p.view.Nodes, labnodestatus.NodeView{
			Name: name, IP: node.IP, Type: node.Type, Role: node.Role,
			Slot: slot, Hypervisor: parent, Reachable: "unknown", State: "unknown", Kubernetes: "unknown",
			Pods: make(map[string]labnodestatus.PodCounts),
		})
	}
	p.baseline = make([]bootCounts, len(p.view.Nodes))
	p.last = make([]bootCounts, len(p.view.Nodes))
	p.lastPort = make([]string, len(p.view.Nodes))
	return p, nil
}

func updateNodeViewState(node *labnodestatus.NodeView) {
	switch {
	case node.Reachable == "up":
		node.State = "booted"
	case node.Reachable == "unknown":
		node.State = "unknown"
	case node.Boot.DHCP || node.Boot.Chain || node.Boot.IPXE || node.Boot.Assets:
		node.State = "booting"
	default:
		node.State = "down"
	}
}

func (p *labProjection) updatePower(power powerman.PowerStatus) {
	values := [...]bool{power.P1, power.P2, power.P3, power.P4, power.P5, power.P6}
	for i, value := range values {
		p.view.Slots[i].Power = "off"
		if value {
			p.view.Slots[i].Power = "on"
		}
	}
}

func (p *labProjection) updatePorts(ports port.PortStatus) {
	for i := range p.view.Nodes {
		node := &p.view.Nodes[i]
		portNumber := "50000"
		if node.Type == "hypervisor" {
			portNumber = "22"
		}
		up, ok := ports[net.JoinHostPort(node.IP, portNumber)]
		if !ok {
			node.Reachable = "unknown"
			updateNodeViewState(node)
			continue
		}
		if up {
			node.Reachable = "up"
		} else {
			if p.lastPort[i] == "up" {
				p.baseline[i] = p.last[i]
				node.Boot = labnodestatus.BootObservations{}
			}
			node.Reachable = "down"
		}
		p.lastPort[i] = node.Reachable
		updateNodeViewState(node)
	}
}

func (p *labProjection) updateLogs(logs common.LogStats) {
	for i := range p.view.Nodes {
		node := &p.view.Nodes[i]
		counts := bootCounts{logs.DHCPServed[node.IP], logs.ChainServed[node.IP], logs.IPXEServed[node.IP], logs.AssetsServed[node.IP]}
		base, last := &p.baseline[i], p.last[i]
		if counts.dhcp < last.dhcp {
			base.dhcp = 0
		}
		if counts.chain < last.chain {
			base.chain = 0
		}
		if counts.ipxe < last.ipxe {
			base.ipxe = 0
		}
		if counts.assets < last.assets {
			base.assets = 0
		}
		node.Boot = labnodestatus.BootObservations{
			DHCP: counts.dhcp > base.dhcp, Chain: counts.chain > base.chain,
			IPXE: counts.ipxe > base.ipxe, Assets: counts.assets > base.assets,
		}
		p.last[i] = counts
		updateNodeViewState(node)
	}
}

func (p *labProjection) updateKubernetes(status kubernetes.KubeStatus) {
	p.view.Clients, p.view.Servers = 0, 0
	for i := range p.view.Nodes {
		node := &p.view.Nodes[i]
		node.Kubernetes = "unknown"
		clear(node.Pods)
		if state, ok := status.Nodes[node.Name]; ok {
			node.Kubernetes = "not-ready"
			if state.Ready && state.Status == "Ready" {
				node.Kubernetes = "ready"
			}
		}
	}
	for name, pod := range status.Pods {
		category := "other"
		switch pod.Namespace {
		case "default":
			category = "default"
			if strings.HasPrefix(name, "counterclient") {
				category = "clients"
				p.view.Clients++
			} else if strings.HasPrefix(name, "counterserver") {
				category = "servers"
				p.view.Servers++
			}
		case "kube-system":
			category = "system"
		case "kube-prometheus-stack":
			category = "monitoring"
		}
		index, ok := p.byName[pod.Node]
		if !ok {
			continue
		}
		counts := p.view.Nodes[index].Pods[category]
		if pod.Status == "Running" {
			counts.Running++
		} else {
			counts.Other++
		}
		p.view.Nodes[index].Pods[category] = counts
	}
}
