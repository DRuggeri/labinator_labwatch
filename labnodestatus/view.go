package labnodestatus

import (
	"maps"
	"slices"
)

// LabView is the scenario topology and its observed state, published in /status.
// Unknown values indicate an observation has not been made, not that a node is down.
type LabView struct {
	Scenario string     `json:"scenario"`
	Slots    []LabSlot  `json:"slots"`
	Nodes    []NodeView `json:"nodes"`
	Clients  int        `json:"clients"`
	Servers  int        `json:"servers"`
}

type LabSlot struct {
	Name  string `json:"name"`
	Power string `json:"power"`
}

type NodeView struct {
	Name       string               `json:"name"`
	IP         string               `json:"ip"`
	Type       string               `json:"type"`
	Role       string               `json:"role"`
	Slot       string               `json:"slot"`
	Hypervisor string               `json:"hypervisor,omitempty"`
	Reachable  string               `json:"reachable"` // TCP endpoint: unknown, up, or down
	State      string               `json:"state"`     // unknown, down, booting, or booted
	Boot       BootObservations     `json:"boot"`
	Kubernetes string               `json:"kubernetes"`
	Pods       map[string]PodCounts `json:"pods"`
}

// BootObservations reports log evidence since the most recent observed port-down
// transition or watcher reset. DHCP is an offer; the flags do not prove a boot succeeded.
type BootObservations struct {
	DHCP   bool `json:"dhcp"`
	Chain  bool `json:"chain"`
	IPXE   bool `json:"ipxe"`
	Assets bool `json:"assets"`
}

type PodCounts struct {
	Running int `json:"running"`
	Other   int `json:"other"`
}

func (v LabView) Clone() LabView {
	v.Slots = slices.Clone(v.Slots)
	v.Nodes = slices.Clone(v.Nodes)
	for i := range v.Nodes {
		v.Nodes[i].Pods = maps.Clone(v.Nodes[i].Pods)
	}
	return v
}
