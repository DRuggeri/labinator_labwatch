package labnodestatus

type LabNodeStatus struct {
	LeftMonitor  LabNodeState
	RightMonitor LabNodeState
	Statusinator LabNodeState
	Node1        LabNodeState
	Node2        LabNodeState
	Node3        LabNodeState
	Node4        LabNodeState
	Node5        LabNodeState
	Node6        LabNodeState
}
type LabNodeState string

const (
	LabNodeStateUnknown      LabNodeState = ""
	LabNodeStateOff          LabNodeState = "Off"
	LabNodeStateOn           LabNodeState = "On"
	LabNodeStatePreparing    LabNodeState = "Preparing"
	LabNodeStateBooting      LabNodeState = "Booting"
	LabNodeStateProvisioning LabNodeState = "Provisioning"
	LabNodeStateSetup        LabNodeState = "Setup"
	LabNodeStateInitializing LabNodeState = "Initializing"
	LabNodeStateFinalizing   LabNodeState = "Finalizing"
	LabNodeStateReady        LabNodeState = "Ready"
	LabNodeStateFailed       LabNodeState = "Failed"
)
