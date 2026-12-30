package main

import (
	"testing"

	"github.com/DRuggeri/labwatch/labnodestatus"
	"github.com/DRuggeri/labwatch/powerman"
	"github.com/DRuggeri/labwatch/talosinitializer"
	"github.com/DRuggeri/labwatch/watchers/common"
	"github.com/DRuggeri/labwatch/watchers/kubernetes"
	"github.com/DRuggeri/labwatch/watchers/port"
)

func testProjection(t *testing.T) *labProjection {
	t.Helper()
	p, err := newLabProjection("example", talosinitializer.ScenarioConfig{Nodes: map[string]talosinitializer.NodeConfig{
		"host": {IP: "192.0.2.1", Type: "hypervisor", NodeName: "node1"},
		"vm":   {IP: "192.0.2.2", Type: "virtual", Role: "worker", Hypervisor: talosinitializer.HypervisorInfo{IP: "192.0.2.1"}},
		"bare": {IP: "192.0.2.3", Type: "physical", NodeName: "node2"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLabProjectionTopologyAndSnapshots(t *testing.T) {
	p := testProjection(t)
	vm := p.view.Nodes[p.byName["vm"]]
	if vm.Slot != "node1" || vm.Hypervisor != "host" || vm.Role != "worker" || vm.Reachable != "unknown" {
		t.Fatalf("unexpected VM: %+v", vm)
	}
	p.updatePower(powerman.PowerStatus{P1: true})
	if p.view.Slots[0].Power != "on" || p.view.Slots[1].Power != "off" {
		t.Fatalf("unexpected power: %+v", p.view.Slots)
	}
	snapshot := (&common.LabStatus{LabView: p.view}).Clone()
	p.view.Slots[0].Power = "off"
	p.view.Nodes[p.byName["vm"]].Pods["clients"] = labnodestatus.PodCounts{Running: 1}
	if snapshot.LabView.Slots[0].Power != "on" || len(snapshot.LabView.Nodes[p.byName["vm"]].Pods) != 0 {
		t.Fatal("snapshot shares mutable data with projection")
	}
	_, err := newLabProjection("bad", talosinitializer.ScenarioConfig{Nodes: map[string]talosinitializer.NodeConfig{
		"vm": {IP: "192.0.2.2", Type: "virtual", Hypervisor: talosinitializer.HypervisorInfo{IP: "192.0.2.9"}},
	}})
	if err == nil {
		t.Fatal("expected invalid hypervisor reference to fail")
	}
}

func TestLabProjectionBootAcrossPortTransitions(t *testing.T) {
	p := testProjection(t)
	ip := "192.0.2.2"
	status := port.PortStatus{ip + ":50000": false}
	p.updatePorts(status)
	p.updateLogs(common.LogStats{DHCPServed: map[string]int{ip: 1}, IPXEServed: map[string]int{ip: 1}})
	node := p.view.Nodes[p.byName["vm"]]
	if node.Reachable != "down" || node.State != "booting" || !node.Boot.DHCP || !node.Boot.IPXE || node.Boot.Assets {
		t.Fatalf("unexpected boot observations: %+v", node)
	}
	status[ip+":50000"] = true
	p.updatePorts(status)
	p.updatePorts(nil)
	status[ip+":50000"] = false
	p.updatePorts(status)
	p.updateLogs(common.LogStats{DHCPServed: map[string]int{ip: 1}, IPXEServed: map[string]int{ip: 1}})
	node = p.view.Nodes[p.byName["vm"]]
	if node.Boot.DHCP || node.Boot.IPXE {
		t.Fatalf("old boot observations resurfaced: %+v", node.Boot)
	}
	p.updateLogs(common.LogStats{DHCPServed: map[string]int{ip: 2}, IPXEServed: map[string]int{ip: 1}})
	if !p.view.Nodes[p.byName["vm"]].Boot.DHCP {
		t.Fatal("new DHCP offer not observed")
	}
	p.updateLogs(common.LogStats{})
	p.updateLogs(common.LogStats{DHCPServed: map[string]int{ip: 1}})
	if !p.view.Nodes[p.byName["vm"]].Boot.DHCP {
		t.Fatal("counter reset did not permit new observations")
	}
	p.updatePorts(nil)
	if p.view.Nodes[p.byName["vm"]].Reachable != "unknown" {
		t.Fatal("missing port must be unknown")
	}
}

func TestLabProjectionKubernetesChanges(t *testing.T) {
	p := testProjection(t)
	status := kubernetes.KubeStatus{
		Nodes: map[string]kubernetes.NodeStatus{"vm": {Ready: true, Status: "Ready"}},
		Pods: map[string]kubernetes.PodStatus{
			"counterclient-1": {Namespace: "default", Node: "vm", Status: "Running"},
			"counterserver-1": {Namespace: "default", Node: "vm", Status: "Pending"},
			"dns":             {Namespace: "kube-system", Node: "bare", Status: "Running"},
			"counterserver-2": {Namespace: "default", Status: "Pending"},
		},
	}
	p.updateKubernetes(status)
	vm := p.view.Nodes[p.byName["vm"]]
	if vm.Kubernetes != "ready" || vm.Pods["clients"].Running != 1 || vm.Pods["servers"].Other != 1 || p.view.Servers != 2 {
		t.Fatalf("unexpected Kubernetes projection: %+v, totals %d/%d", vm, p.view.Clients, p.view.Servers)
	}
	status.Pods["counterclient-1"] = kubernetes.PodStatus{Namespace: "default", Node: "bare", Status: "Running"}
	delete(status.Pods, "counterserver-1")
	delete(status.Nodes, "vm")
	p.updateKubernetes(status)
	vm = p.view.Nodes[p.byName["vm"]]
	bare := p.view.Nodes[p.byName["bare"]]
	if vm.Kubernetes != "unknown" || len(vm.Pods) != 0 || bare.Pods["clients"].Running != 1 || p.view.Servers != 1 {
		t.Fatalf("stale Kubernetes state: vm=%+v bare=%+v", vm, bare)
	}
}
