package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/DRuggeri/labwatch/wledmanager"
)

const defaultPort = "/dev/serial/by-id/usb-1a86_USB_Serial-if00-port0"

type manager interface {
	Get() (string, error)
	SetSegment(bool, string, *int, *int, [][]int, ...wledmanager.Seg) (string, error)
	Close() error
}

func main() {
	err := run(os.Args[1:], os.Stdout, func(port string, baud uint) (manager, error) {
		return wledmanager.NewWLEDManager(port, baud, true)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer, open func(string, uint) (manager, error)) (err error) {
	if len(args) == 0 || (args[0] != "get" && args[0] != "set") {
		return errors.New("usage: wledmanager <get|set> [options]")
	}
	action := args[0]
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	port := flags.String("port", defaultPort, "serial port")
	baud := flags.Uint("baud", 115200, "serial baud rate")
	segment := flags.String("segment", "", "segment ID (default: all)")
	var effectFlag, colors, preset string
	var speed, intensity int
	if action == "set" {
		flags.StringVar(&effectFlag, "effect", "", "effect: solid, blink, breathe, heartbeat")
		flags.IntVar(&speed, "speed", 0, "effect speed (0-255)")
		flags.IntVar(&intensity, "intensity", 0, "effect intensity (0-255)")
		flags.StringVar(&colors, "colors", "", "JSON array of RGB or RGBW arrays")
		flags.StringVar(&preset, "preset", "", "preset: solid, blink, breathe, heartbeat (explicit settings override preset)")
	}
	flags.Usage = func() {
		fmt.Fprintf(out, "Usage: wledmanager %s [options]\n", action)
		flags.SetOutput(out)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	specified := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { specified[f.Name] = true })
	var segmentID int
	if specified["segment"] {
		segmentID, err = strconv.Atoi(*segment)
		if err != nil || segmentID < 0 {
			return fmt.Errorf("invalid segment ID %q", *segment)
		}
	}

	var speedPtr, intensityPtr *int
	var colorValues [][]int
	var effect string
	if action == "set" {
		if specified["preset"] {
			p, ok := wledmanager.Presets[preset]
			if !ok {
				return fmt.Errorf("unknown preset %q", preset)
			}
			effect, speedPtr, intensityPtr, colorValues = p.EffectId, p.Speed, p.Intensity, p.Colors
		}
		if specified["effect"] {
			effect = effectFlag
		}
		if effect != "" && effect != "solid" && effect != "blink" && effect != "breathe" && effect != "heartbeat" {
			return fmt.Errorf("unknown effect %q", effect)
		}
		if specified["speed"] {
			speedPtr = &speed
		}
		if specified["intensity"] {
			intensityPtr = &intensity
		}
		if specified["colors"] {
			if err := json.Unmarshal([]byte(colors), &colorValues); err != nil {
				return fmt.Errorf("invalid colors: %w", err)
			}
		}
	}

	m, err := open(*port, *baud)
	if err != nil {
		return fmt.Errorf("open WLED manager: %w", err)
	}
	defer func() {
		if closeErr := m.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close WLED manager: %w", closeErr))
		}
	}()

	var ids []wledmanager.Seg
	if action == "set" && specified["segment"] {
		ids = append(ids, wledmanager.Seg(strconv.Itoa(segmentID)))
	} else {
		response, err := m.Get()
		if err != nil {
			return fmt.Errorf("get WLED state: %w", err)
		}
		if err = validateResponse(response); err != nil {
			return err
		}
		if action == "get" && !specified["segment"] {
			_, err = fmt.Fprintln(out, strings.TrimSpace(response))
			return err
		}
		segments, err := stateSegments(response)
		if err != nil {
			return err
		}
		for _, s := range segments {
			if action == "get" && s.id == segmentID {
				_, err = fmt.Fprintln(out, string(s.raw))
				return err
			}
			ids = append(ids, wledmanager.Seg(strconv.Itoa(s.id)))
		}
		if action == "get" {
			return fmt.Errorf("segment %d not found", segmentID)
		}
		if len(ids) == 0 {
			return errors.New("WLED state contains no segments")
		}
	}
	response, err := m.SetSegment(true, effect, speedPtr, intensityPtr, colorValues, ids...)
	if err != nil {
		return fmt.Errorf("set WLED segments: %w", err)
	}
	return validateResponse(response)
}

func validateResponse(response string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(response), &object); err != nil {
		return fmt.Errorf("decode WLED response: %w, response: %s", err, string(response))
	}
	if object == nil {
		return errors.New("WLED response is not an object")
	}
	if raw, ok := object["error"]; ok {
		var code int
		if err := json.Unmarshal(raw, &code); err != nil {
			return fmt.Errorf("decode WLED error: %w", err)
		}
		if code != 0 {
			return fmt.Errorf("WLED returned error code %d", code)
		}
	}
	return nil
}

type stateSegment struct {
	id  int
	raw json.RawMessage
}

func stateSegments(response string) ([]stateSegment, error) {
	var state struct {
		Segments []json.RawMessage `json:"seg"`
		State    *struct {
			Segments []json.RawMessage `json:"seg"`
		} `json:"state"`
	}
	if err := json.Unmarshal([]byte(response), &state); err != nil {
		return nil, fmt.Errorf("decode WLED state: %w", err)
	}
	rawSegments := state.Segments
	if state.State != nil {
		rawSegments = state.State.Segments
	}
	if rawSegments == nil {
		return nil, errors.New("WLED response has no segment list")
	}
	segments := make([]stateSegment, 0, len(rawSegments))
	for _, raw := range rawSegments {
		var segment struct {
			ID *int `json:"id"`
		}
		if err := json.Unmarshal(raw, &segment); err != nil {
			return nil, fmt.Errorf("decode WLED segment: %w", err)
		}
		if segment.ID == nil || *segment.ID < 0 {
			return nil, errors.New("WLED segment has invalid or missing ID")
		}
		segments = append(segments, stateSegment{id: *segment.ID, raw: raw})
	}
	return segments, nil
}
