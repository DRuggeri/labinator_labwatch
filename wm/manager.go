package wm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/xgb/xproto"
	"github.com/BurntSushi/xgbutil"
	"github.com/BurntSushi/xgbutil/ewmh"
	"github.com/BurntSushi/xgbutil/icccm"
	"github.com/BurntSushi/xgbutil/xrect"
	"github.com/BurntSushi/xgbutil/xwindow"
)

type ProcManager struct {
	cmdsMu sync.Mutex
	cmds   map[ManagedWindowScreen]*exec.Cmd
	xMu    sync.RWMutex
	x      *xgbutil.XUtil
	log    slog.Logger
}

type ManagedWindowScreen int

const WMScreenLeft = 1
const WMScreenRight = 2

// Deprecated: use WMScreenLeft.
const WMScreenTop = WMScreenLeft

// Deprecated: use WMScreenRight.
const WMScreenBottom = WMScreenRight

// TODO - await start of x session

func NewWindowsManager(ctx context.Context, log *slog.Logger) *ProcManager {
	if os.Getenv("DISPLAY") == "" {
		os.Setenv("DISPLAY", ":0")
	}

	m := &ProcManager{
		log:  *log.With("operation", "WindowsManager"),
		cmds: make(map[ManagedWindowScreen]*exec.Cmd),
	}

	// If the X server isn't up yet or not available, try until it is
	go func() {
		for {
			x, err := m.getConnection()
			if err != nil {
				m.log.Debug("failed to connect to X session", "error", err)
				time.Sleep(time.Second)
				continue
			}
			for {
				e, err := x.Conn().WaitForEvent()
				if e == nil && err == nil {
					// connection closed when both are nil - break out of
					// the inner loop and enter reconnect loop
					m.xMu.Lock()
					m.x = nil
					m.xMu.Unlock()
					break
				}
			}
		}
	}()

	return m
}

func (m *ProcManager) StartWindow(ctx context.Context, cmd *exec.Cmd, s ManagedWindowScreen) error {
	x, err := m.awaitConnection(ctx)
	if err != nil {
		return err
	}

	beforeStartClientIds, err := ewmh.ClientListGet(x)
	if err != nil {
		return fmt.Errorf("failed to get client list: %w", err)
	}

	rightScreen, err := findRightScreen(beforeStartClientIds, func(id xproto.Window) (xrect.Rect, error) {
		name, err := icccm.WmNameGet(x, id)
		if err != nil || name != "pcmanfm" {
			return nil, nil
		}
		return xwindow.New(x, id).DecorGeometry()
	})
	if err != nil {
		return err
	}

	m.Kill(s)
	beforeStartClientIds, err = ewmh.ClientListGet(x)
	if err != nil {
		return fmt.Errorf("failed to get client list: %w", err)
	}

	err = cmd.Start()
	if err != nil {
		return fmt.Errorf("failed to start command: %w", err)
	}
	m.cmdsMu.Lock()
	m.cmds[s] = cmd
	m.cmdsMu.Unlock()

	var newId xproto.Window
	// Wait for window to open
	for {
		ids, err := ewmh.ClientListGet(x)
		if err != nil {
			return fmt.Errorf("failed to get client list during loop: %w", err)
		}

		for _, id := range ids {
			if !slices.Contains(beforeStartClientIds, id) {
				newId = id
				break
			}
		}

		if newId == 0 {
			time.Sleep(time.Millisecond * 100)
		} else {
			break
		}
	}

	// Move and fullscreen our window
	m.log.Debug("new id detected", "id", newId)
	win := xwindow.New(x, newId)
	ewmh.WmStateReq(x, newId, ewmh.StateRemove, "_NET_WM_STATE_FULLSCREEN")
	win.MoveResize(rightScreen.X(), rightScreen.Y(), rightScreen.Width(), rightScreen.Height())
	ewmh.WmStateReq(x, newId, ewmh.StateAdd, "_NET_WM_STATE_FULLSCREEN")

	return nil
}

func (m *ProcManager) Kill(s ManagedWindowScreen) {
	m.cmdsMu.Lock()
	defer m.cmdsMu.Unlock()
	if m.cmds[s] != nil {
		m.log.Debug("existing process is running", "pid", m.cmds[s].Process.Pid)
		m.cmds[s].Process.Signal(syscall.SIGTERM)
		m.cmds[s].Wait()
		m.cmds[s] = nil
	}
}

func (m *ProcManager) awaitConnection(ctx context.Context) (*xgbutil.XUtil, error) {
	for {
		m.xMu.RLock()
		x := m.x
		m.xMu.RUnlock()
		if x != nil {
			return x, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for X connection: %w", ctx.Err())
		case <-time.After(time.Millisecond * 100):
		}
	}
}

func (m *ProcManager) getConnection() (*xgbutil.XUtil, error) {
	x, err := xgbutil.NewConn()
	if err != nil {
		return nil, err
	}
	m.log.Info("connected to X session")
	m.xMu.Lock()
	m.x = x
	m.xMu.Unlock()
	return x, nil
}

func findRightScreen(ids []xproto.Window, geometry func(xproto.Window) (xrect.Rect, error)) (xrect.Rect, error) {
	var geometryErr error
	for _, id := range ids {
		geom, err := geometry(id)
		if err != nil {
			geometryErr = errors.Join(geometryErr, err)
			continue
		}
		if geom != nil && geom.X() > 0 {
			return geom, nil
		}
	}
	if geometryErr != nil {
		return nil, fmt.Errorf("failed to find right screen geometry: %w", geometryErr)
	}
	return nil, errors.New("failed to find right screen geometry: no pcmanfm desktop on the right screen")
}
