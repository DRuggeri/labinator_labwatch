package wledmanager

import (
	"context"

	"github.com/DRuggeri/labwatch/labnodestatus"
)

func LabNodeStateToPreset(state labnodestatus.LabNodeState) Preset {
	switch state {
	case labnodestatus.LabNodeStateOff:
		return Presets["off"]
	case labnodestatus.LabNodeStatePreparing:
		return CustomPreset("breathe", "slow", "white", "black", "black")
	case labnodestatus.LabNodeStateBooting:
		return CustomPreset("heartbeat", "slow", "red", "black", "black")
	case labnodestatus.LabNodeStateProvisioning:
		return CustomPreset("breathe", "slow", "yellow", "black", "black")
	case labnodestatus.LabNodeStateSetup:
		return CustomPreset("breathe", "medium", "green", "black", "black")
	case labnodestatus.LabNodeStateInitializing:
		return CustomPreset("spin", "medium", "blue", "black", "black")
	case labnodestatus.LabNodeStateFinalizing:
		return CustomPreset("spin", "medium", "blue", "white", "black")
	case labnodestatus.LabNodeStateReady:
		return CustomPreset("solid", "medium", "white", "black", "black")
	case labnodestatus.LabNodeStateFailed:
		return CustomPreset("solid", "medium", "red", "black", "black")
	}
	return CustomPreset("blink", "fast", "orange")
}

func (m *WLEDManager) Watch(controlContext context.Context, resultChan <-chan labnodestatus.LabNodeStatus) {
	curStatus := labnodestatus.LabNodeStatus{}
	for {
		select {
		case <-controlContext.Done():
			return
		case s := <-resultChan:
			newSegs := []Segment{}
			changed := false

			if s.LeftMonitor != labnodestatus.LabNodeStateUnknown && curStatus.LeftMonitor != s.LeftMonitor {
				changed = true
				p := LabNodeStateToPreset(s.LeftMonitor)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("leftmonitor"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.RightMonitor != labnodestatus.LabNodeStateUnknown && curStatus.RightMonitor != s.RightMonitor {
				changed = true
				p := LabNodeStateToPreset(s.RightMonitor)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("rightmonitor"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Statusinator != labnodestatus.LabNodeStateUnknown && curStatus.Statusinator != s.Statusinator {
				changed = true
				p := LabNodeStateToPreset(s.Statusinator)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("statusinator"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Node1 != labnodestatus.LabNodeStateUnknown && curStatus.Node1 != s.Node1 {
				changed = true
				p := LabNodeStateToPreset(s.Node1)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("node1"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Node2 != labnodestatus.LabNodeStateUnknown && curStatus.Node2 != s.Node2 {
				changed = true
				p := LabNodeStateToPreset(s.Node2)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("node2"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Node3 != labnodestatus.LabNodeStateUnknown && curStatus.Node3 != s.Node3 {
				changed = true
				p := LabNodeStateToPreset(s.Node3)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("node3"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Node4 != labnodestatus.LabNodeStateUnknown && curStatus.Node4 != s.Node4 {
				changed = true
				p := LabNodeStateToPreset(s.Node4)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("node4"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Node5 != labnodestatus.LabNodeStateUnknown && curStatus.Node5 != s.Node5 {
				changed = true
				p := LabNodeStateToPreset(s.Node5)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("node5"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}
			if s.Node6 != labnodestatus.LabNodeStateUnknown && curStatus.Node6 != s.Node6 {
				changed = true
				p := LabNodeStateToPreset(s.Node6)
				newSegs = append(newSegs, Segment{
					ID:        parseSegment("node6"),
					Color:     p.Colors,
					EffectId:  intPtr(parseEffect(p.EffectId)),
					Speed:     p.Speed,
					Intensity: p.Intensity,
				})
			}

			if changed {
				m.log.Debug("changes detected, sending command", "segments", newSegs)
				resp, err := m.SendCommand(WLEDState{Segments: newSegs})
				if err != nil {
					m.log.Error("Failed to send command", "error", err)
				}
				m.log.Debug("sent command successfully", "response", resp)
			}
		}
	}
}
