package wm

import (
	"context"
	"errors"
	"os/exec"
	"testing"

	"github.com/BurntSushi/xgb/xproto"
	"github.com/BurntSushi/xgbutil/xrect"
)

func TestFindRightScreen(t *testing.T) {
	geometryErr := errors.New("geometry unavailable")
	left := xrect.New(0, 100, 1920, 1080)
	right := xrect.New(1920, 0, 1920, 1080)
	tests := []struct {
		name    string
		rects   map[xproto.Window]xrect.Rect
		errs    map[xproto.Window]error
		want    xrect.Rect
		wantErr error
	}{
		{name: "missing desktop", rects: map[xproto.Window]xrect.Rect{1: left}},
		{name: "geometry error", errs: map[xproto.Window]error{2: geometryErr}, wantErr: geometryErr},
		{name: "right desktop", rects: map[xproto.Window]xrect.Rect{1: left, 3: right}, errs: map[xproto.Window]error{2: geometryErr}, want: right},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := findRightScreen([]xproto.Window{1, 2, 3}, func(id xproto.Window) (xrect.Rect, error) {
				return tt.rects[id], tt.errs[id]
			})
			if tt.want == nil {
				if err == nil {
					t.Fatal("expected an error when the right screen is unavailable")
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got (%v, %v), want (%v, nil)", got, err, tt.want)
			}
		})
	}
}

func TestStartWindowCanceledWhileWaitingForConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := exec.Command("unused")
	m := &ProcManager{}
	err := m.StartWindow(ctx, cmd, WMScreenRight)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if cmd.Process != nil {
		t.Fatal("command started without an X connection")
	}
}
