package wledmanager

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

type Preset struct {
	EffectId  string  `json:"effectId"`
	Speed     *int    `json:"speed"`
	Intensity *int    `json:"intensity"`
	Colors    [][]int `json:"colors"`
}

type Segment struct {
	ID        int     `json:"id"`
	On        *bool   `json:"on,omitempty"`
	Color     [][]int `json:"col,omitempty"`
	EffectId  *int    `json:"fx,omitempty"`
	Speed     *int    `json:"sx,omitempty"`
	Intensity *int    `json:"ix,omitempty"`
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

var segments = map[string]string{
	"leftmonitor":  "0",
	"rightmonitor": "1",
	"Statusinator": "2",
	"Ignore":       "3",
	"Node1":        "4",
	"Node2":        "5",
	"Node3":        "6",
	"Node4":        "7",
	"Node5":        "8",
	"Node6":        "9",
}

func NewWLEDManager(portName string, baudRate uint, verbose bool) (*WLEDManager, error) {
	if baudRate == 0 {
		baudRate = 115200
	}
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

func (m *WLEDManager) SetSegmentToPreset(on bool, preset string, seg ...string) (string, error) {
	segs := make([]Segment, len(seg))
	for i, s := range seg {
		p, ok := Presets[preset]
		if !ok {
			continue
		}
		segs[i] = Segment{
			ID:        parseSegment(s),
			On:        boolPtr(on),
			Color:     p.Colors,
			EffectId:  intPtr(parseEffect(p.EffectId)),
			Speed:     p.Speed,
			Intensity: p.Intensity,
		}
	}
	return m.SendCommand(WLEDState{Segments: segs})
}

func (m *WLEDManager) SetSegment(on bool, effect string, speed *int, intensity *int, colors [][]int, seg ...string) (string, error) {
	segs := make([]Segment, len(seg))
	for i, s := range seg {
		segs[i] = Segment{
			ID:        parseSegment(s),
			On:        boolPtr(on),
			Color:     colors,
			Speed:     speed,
			Intensity: intensity,
		}
		if effect != "" {
			segs[i].EffectId = intPtr(parseEffect(effect))
		}
	}
	return m.SendCommand(WLEDState{Segments: segs})
}

func ValidSegment(s string) bool {
	return parseSegment(s) != -1
}

func parseSegment(segment string) int {
	if id, ok := segments[segment]; ok {
		if parsed, err := strconv.Atoi(id); err == nil {
			return parsed
		}
	}
	if id, err := strconv.Atoi(segment); err == nil {
		return id
	}
	return -1
}

func parseEffect(effect string) int {
	switch effect {
	case "solid":
		return 0
	case "blink":
		return 1
	case "breathe":
		return 12
	case "spin":
		return 15
	case "heartbeat":
		return 100
	default:
		id, _ := strconv.Atoi(effect)
		return id
	}
}

func parsePreset(preset string) *Preset {
	if p, ok := Presets[preset]; ok {
		return &p
	}
	return nil
}

func (m *WLEDManager) SendCommand(state WLEDState) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	state.Transition = intPtr(30)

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

func (m *WLEDManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := r.URL.Query().Get("action")
	state := WLEDState{}

	switch action {
	case "set":
		state.On = boolPtr(true)
		segmentState := Segment{}
		if intensity := r.URL.Query().Get("intensity"); intensity != "" {
			if parsed, err := strconv.Atoi(intensity); err == nil {
				segmentState.Intensity = intPtr(parsed)
			}
		}
		if effect := r.URL.Query().Get("effect"); effect != "" {
			segmentState.EffectId = intPtr(parseEffect(effect))
		}
		if speed := r.URL.Query().Get("speed"); speed != "" {
			if parsed, err := strconv.Atoi(speed); err == nil {
				segmentState.Speed = intPtr(parsed)
			}
		}
		if color := r.URL.Query().Get("color"); color != "" {
			var colorValues [][]int
			if err := json.Unmarshal([]byte(color), &colorValues); err != nil {
				http.Error(w, fmt.Sprintf("invalid colors: %v", err), http.StatusBadRequest)
				return
			}
			segmentState.Color = colorValues
		}
		if preset := r.URL.Query().Get("preset"); preset != "" {
			if p := parsePreset(preset); p != nil {
				segmentState.Color = p.Colors
				segmentState.Intensity = p.Intensity
				segmentState.EffectId = intPtr(parseEffect(p.EffectId))
				segmentState.Speed = p.Speed
			}
		}
		if on := r.URL.Query().Get("on"); on != "" {
			if parsed, err := strconv.ParseBool(on); err == nil {
				state.On = boolPtr(parsed)
			}
		}
		if segment := r.URL.Query().Get("segment"); segment != "" {
			segments := strings.Split(segment, ",")
			if len(segments) > 0 {
				for _, seg := range segments {
					segCopy := segmentState
					id := parseSegment(seg)
					if id != -1 {
						segCopy.ID = id
						state.Segments = append(state.Segments, segCopy)
					}
				}
			}
		}

		if _, err := m.SendCommand(state); err != nil {
			http.Error(w, fmt.Sprintf("failed to send command: %v", err), http.StatusInternalServerError)
			return
		}
	case "off":
		state.On = boolPtr(false)
		if _, err := m.SendCommand(state); err != nil {
			http.Error(w, fmt.Sprintf("failed to send command: %v", err), http.StatusInternalServerError)
			return
		}
	case "on":
		state.On = boolPtr(true)
		if _, err := m.SendCommand(state); err != nil {
			http.Error(w, fmt.Sprintf("failed to send command: %v", err), http.StatusInternalServerError)
			return
		}
	default:
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusOK)
}
