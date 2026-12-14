package wledmanager

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jacobsa/go-serial/serial"
)

var Presets = map[string]Preset{
	"solid": {
		EffectId:  "solid",
		Speed:     intPtr(0),
		Intensity: intPtr(255),
		Colors:    [][]int{{255, 255, 255}},
	},
	"blink": {
		EffectId:  "blink",
		Speed:     intPtr(1),
		Intensity: intPtr(255),
		Colors:    [][]int{{255, 255, 255}},
	},
	"breathe": {
		EffectId:  "breathe",
		Speed:     intPtr(2),
		Intensity: intPtr(255),
		Colors:    [][]int{{255, 255, 255}},
	},
	"heartbeat": {
		EffectId:  "heartbeat",
		Speed:     intPtr(3),
		Intensity: intPtr(255),
		Colors:    [][]int{{255, 255, 255}},
	},
}

type Preset struct {
	EffectId  string  `json:"effectId"`
	Speed     *int    `json:"speed"`
	Intensity *int    `json:"intensity"`
	Colors    [][]int `json:"colors"`
}

type Segment struct {
	ID  int     `json:"id"`
	Col [][]int `json:"col,omitempty"`
	FX  *int    `json:"fx,omitempty"`
	SX  *int    `json:"sx,omitempty"`
	IX  *int    `json:"ix,omitempty"`
}

type WLEDState struct {
	On         *bool     `json:"on,omitempty"`
	Brightness *int      `json:"bri,omitempty"`
	Transition *int      `json:"tt,omitempty"`
	Preset     *int      `json:"ps,omitempty"`
	Segments   []Segment `json:"seg,omitempty"`
	Verbose    bool      `json:"v,omitempty"`
}

type WLEDManager struct {
	port    io.ReadWriteCloser
	reader  *bufio.Reader
	verbose bool
	mu      sync.Mutex
}

type Seg string

const (
	ALL           Seg = "all"
	Left_Monitor  Seg = "0"
	Right_Monitor Seg = "1"
	Statusinator  Seg = "2"
	Ignore        Seg = "3"
	Node1         Seg = "4"
	Node2         Seg = "5"
	Node3         Seg = "6"
	Node4         Seg = "7"
	Node5         Seg = "8"
	Node6         Seg = "9"
)

func NewWLEDManager(portName string, baudRate uint, verbose bool) (*WLEDManager, error) {
	options := serial.OpenOptions{
		PortName:              portName,
		BaudRate:              baudRate,
		DataBits:              8,
		StopBits:              1,
		ParityMode:            serial.PARITY_NONE,
		MinimumReadSize:       0,
		InterCharacterTimeout: 500,
	}

	port, err := serial.Open(options)
	if err != nil {
		return nil, fmt.Errorf("open serial port: %w", err)
	}

	// Give USB-CDC / microcontroller serial lines time to settle after open.
	time.Sleep(200 * time.Millisecond)

	return &WLEDManager{
		port:    port,
		reader:  bufio.NewReader(port),
		mu:      sync.Mutex{},
		verbose: verbose,
	}, nil
}

func (m *WLEDManager) Close() error {
	return m.port.Close()
}

// Get requests and returns the current WLED state and device information.
func (m *WLEDManager) Get() (string, error) {
	return m.SendCommand(WLEDState{Verbose: true})
}

func (m *WLEDManager) SetSegmentToPreset(on bool, preset string, seg ...Seg) (string, error) {
	segs := make([]Segment, len(seg))
	for i, s := range seg {
		p, ok := Presets[preset]
		if !ok {
			continue
		}
		segs[i] = Segment{
			ID:  parseSegment(s),
			Col: p.Colors,
			FX:  intPtr(parseEffect(p.EffectId)),
			SX:  p.Speed,
			IX:  p.Intensity,
		}
	}
	return m.SendCommand(WLEDState{Segments: segs})
}

func (m *WLEDManager) SetSegment(on bool, effect string, speed *int, intensity *int, colors [][]int, seg ...Seg) (string, error) {
	segs := make([]Segment, len(seg))
	for i, s := range seg {
		segs[i] = Segment{
			ID:  parseSegment(s),
			Col: colors,
			SX:  speed,
			IX:  intensity,
		}
		if effect != "" {
			segs[i].FX = intPtr(parseEffect(effect))
		}
	}
	return m.SendCommand(WLEDState{Segments: segs})
}

func parseSegment(seg Seg) int {
	switch seg {
	case ALL:
		return 0
	case Left_Monitor:
		return 0
	case Right_Monitor:
		return 1
	case Statusinator:
		return 2
	case Ignore:
		return 3
	case Node1:
		return 4
	case Node2:
		return 5
	case Node3:
		return 6
	case Node4:
		return 7
	case Node5:
		return 8
	case Node6:
		return 9
	default:
		if id, err := strconv.Atoi(string(seg)); err == nil && id >= 0 {
			return id
		}
		return 0
	}
}

func parseEffect(effect string) int {
	switch effect {
	case "solid":
		return 0
	case "blink":
		return 1
	case "breathe":
		return 2
	case "heartbeat":
		return 100
	default:
		return 0
	}
}

func (m *WLEDManager) SendCommand(state WLEDState) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	payload, err := m.buildPayload(state)
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}

	written, err := m.port.Write(payload)
	if err != nil {
		return "", fmt.Errorf("write payload: %w", err)
	}
	if written != len(payload) {
		return "", fmt.Errorf("write payload: %w", io.ErrShortWrite)
	}

	if !m.verbose && !state.Verbose {
		return "", nil
	}

	return m.readLineWithTimeout(2 * time.Second)
}

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func (m *WLEDManager) buildPayload(state WLEDState) ([]byte, error) {
	state.Verbose = state.Verbose || m.verbose
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func (m *WLEDManager) readLineWithTimeout(timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var response strings.Builder
	for time.Now().Before(deadline) {
		line, err := m.reader.ReadString('\n')
		response.WriteString(line)
		if err == nil {
			return response.String(), nil
		}
		if err != io.EOF {
			return "", err
		}
	}
	return "", fmt.Errorf("timed out after %s waiting for WLED response", timeout)
}
