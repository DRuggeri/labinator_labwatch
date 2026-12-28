package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/DRuggeri/labwatch/wledmanager"
)

const defaultPort = "/dev/serial/by-id/usb-1a86_USB_Serial-if00-port0"

type manager interface {
	Get() (string, error)
	SetSegment(bool, string, *int, *int, [][]int, ...string) (string, error)
	Close() error
}

type options struct {
	port, segment, effect, colors, preset, on string
	baud                                      uint
	speed, intensity                          int
}

func newFlags(action string, out io.Writer) (*flag.FlagSet, *options) {
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(out)
	opts := &options{}
	flags.StringVar(&opts.port, "port", defaultPort, "serial port")
	flags.UintVar(&opts.baud, "baud", 115200, "serial baud rate")
	flags.StringVar(&opts.segment, "segment", "", "non-negative segment ID (default: all)")
	if action == "set" {
		flags.StringVar(&opts.effect, "effect", "", "effect: solid, blink, breathe, heartbeat")
		flags.StringVar(&opts.on, "on", "", "turn on (true/false)")
		flags.IntVar(&opts.speed, "speed", 0, "effect speed (normally 0-255; sent as provided)")
		flags.IntVar(&opts.intensity, "intensity", 0, "effect intensity (normally 0-255; sent as provided)")
		flags.StringVar(&opts.colors, "colors", "", "JSON array of RGB or RGBW integer arrays")
		flags.StringVar(&opts.preset, "preset", "", "preset: solid, blink, breathe, heartbeat (explicit settings override preset)")
	}
	return flags, opts
}

func usage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  wledmanager get [options]
  wledmanager set [options]
  wledmanager -h | --help

Commands:
  get  Print the full WLED response, or one segment with -segment.
  set  Update all device segments, or one segment with -segment.

Options must follow the command, in any order. Use -name value, --name value,
-name=value, or --name=value. No positional arguments are accepted after the
command; -- ends option parsing. Use -h or --help after a command for help.

Get options:`)
	getFlags, _ := newFlags("get", out)
	getFlags.PrintDefaults()
	fmt.Fprintln(out, "\nSet options:")
	setFlags, _ := newFlags("set", out)
	setFlags.PrintDefaults()
	fmt.Fprintln(out, `
Set options not explicitly supplied are left unchanged unless supplied by a
preset. Explicit effect, speed, intensity, and colors override preset values.
Speed, intensity, and color values are sent to WLED without range validation.

Examples:
  wledmanager get --port /dev/ttyUSB0 --segment 0
  wledmanager set --segment 0 --preset blink --speed 100
  wledmanager set --colors '[[255,0,0],[0,0,0]]'`)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	err := run(os.Args[1:], os.Stdout, func(port string, baud uint) (manager, error) {
		return wledmanager.NewWLEDManager(port, baud, true, logger)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer, open func(string, uint) (manager, error)) (err error) {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		usage(out)
		return nil
	}
	if len(args) == 0 || (args[0] != "get" && args[0] != "set") {
		var help strings.Builder
		usage(&help)
		return errors.New(strings.TrimSpace(help.String()))
	}
	action := args[0]
	flags, opts := newFlags(action, io.Discard)
	flags.Usage = func() {
		usage(out)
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
	segmentId := "unset"
	if specified["segment"] {
		if !wledmanager.ValidSegment(opts.segment) {
			return fmt.Errorf("invalid segment ID %q", opts.segment)
		}
		segmentId = opts.segment
	}

	var speedPtr, intensityPtr *int
	var colorValues [][]int
	var effect string
	on := true
	if action == "set" {
		if specified["preset"] {
			p, ok := wledmanager.Presets[opts.preset]
			if !ok {
				return fmt.Errorf("unknown preset %q", opts.preset)
			}
			effect, speedPtr, intensityPtr, colorValues = p.EffectId, p.Speed, p.Intensity, p.Colors
		}
		if specified["effect"] {
			effect = opts.effect
		}
		if specified["speed"] {
			speedPtr = &opts.speed
		}
		if specified["intensity"] {
			intensityPtr = &opts.intensity
		}
		if specified["colors"] {
			if err := json.Unmarshal([]byte(opts.colors), &colorValues); err != nil {
				return fmt.Errorf("invalid colors: %w", err)
			}
		}
		if specified["on"] {
			stateOn, err := strconv.ParseBool(opts.on)
			if err != nil {
				return fmt.Errorf("invalid value for on: %w", err)
			}
			on = stateOn
		}
	}

	m, err := open(opts.port, opts.baud)
	if err != nil {
		return fmt.Errorf("open WLED manager: %w", err)
	}
	defer func() {
		if closeErr := m.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close WLED manager: %w", closeErr))
		}
	}()

	var ids []string
	if action == "set" && specified["segment"] {
		if !wledmanager.ValidSegment(opts.segment) {
			return fmt.Errorf("invalid segment ID %q", opts.segment)
		}
		ids = append(ids, opts.segment)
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
			if action == "get" && s.id == segmentId {
				_, err = fmt.Fprintln(out, string(s.raw))
				return err
			}
			ids = append(ids, s.id)
		}
		if action == "get" {
			return fmt.Errorf("segment %s not found", segmentId)
		}
		if len(ids) == 0 {
			return errors.New("WLED state contains no segments")
		}
	}
	response, err := m.SetSegment(on, effect, speedPtr, intensityPtr, colorValues, ids...)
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
	id  string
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
		segments = append(segments, stateSegment{id: strconv.Itoa(*segment.ID), raw: raw})
	}
	return segments, nil
}
