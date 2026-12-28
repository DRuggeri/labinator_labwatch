package wledmanager

import "strings"

type Preset struct {
	EffectId  string  `json:"effectId"`
	Speed     *int    `json:"speed"`
	Intensity *int    `json:"intensity"`
	Colors    [][]int `json:"colors"`
}

var Presets = map[string]Preset{
	"off": {
		EffectId:  "solid",
		Speed:     intPtr(0),
		Intensity: intPtr(0),
		Colors:    [][]int{{0, 0, 0, 0}},
	},
	"solid": {
		EffectId:  "solid",
		Speed:     intPtr(0),
		Intensity: intPtr(255),
		Colors:    [][]int{{255, 255, 255, 255}},
	},
	"blink": {
		EffectId:  "blink",
		Speed:     intPtr(1),
		Intensity: intPtr(255),
		Colors:    [][]int{{255, 255, 255}},
	},
	"breathe": {
		EffectId:  "breathe",
		Speed:     intPtr(0),
		Intensity: intPtr(128),
		Colors: [][]int{
			{203, 219, 255, 255},
			{0, 0, 0, 0},
			{0, 0, 0, 0},
		},
	},
	"heartbeat": {
		EffectId:  "heartbeat",
		Speed:     intPtr(0),
		Intensity: intPtr(32),
		Colors:    [][]int{{255, 0, 0}},
	},
	"spin": {
		EffectId:  "spin",
		Speed:     intPtr(128),
		Intensity: intPtr(128),
		Colors:    [][]int{{0, 0, 255}},
	},
}

func CustomPreset(name string, speed string, colors ...string) Preset {
	p, ok := Presets[name]
	if !ok {
		return Presets["off"]
	}

	if len(colors) > 0 {
		setColors := [][]int{}
		for _, color := range colors {
			if color != "" {
				switch strings.ToLower(color) {
				case "red":
					setColors = append(setColors, []int{255, 0, 0, 0})
				case "orange":
					setColors = append(setColors, []int{255, 165, 0, 0})
				case "yellow":
					setColors = append(setColors, []int{255, 255, 0, 0})
				case "green":
					setColors = append(setColors, []int{0, 255, 0, 0})
				case "blue":
					setColors = append(setColors, []int{0, 0, 255, 0})
				case "indigo":
					setColors = append(setColors, []int{75, 0, 130, 0})
				case "violet":
					setColors = append(setColors, []int{238, 130, 238, 0})
				case "white":
					setColors = append(setColors, []int{255, 255, 255, 255})
				case "black":
					setColors = append(setColors, []int{0, 0, 0, 0})
				}
			}
		}
		p.Colors = setColors
	}
	if speed != "" {
		switch strings.ToLower(speed) {
		case "slow":
			p.Speed = intPtr(1)
		case "medium":
			p.Speed = intPtr(128)
		case "fast":
			p.Speed = intPtr(255)
		}
	}
	return p
}
