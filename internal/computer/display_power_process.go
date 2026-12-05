package computer

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// Process handles are never restored from PID files. caffeinate itself has a
// timeout and watches this host PID; a host crash cannot leave an indefinite
// assertion. No shell, key events, passwords, sudo, or security setting writes.
type displayHold struct {
	cancel context.CancelFunc
	done   chan struct{}
	until  int64
	err    error
}
type displayHolds struct {
	mu    sync.Mutex
	holds map[string]*displayHold
}

var currentDisplayHolds = &displayHolds{holds: map[string]*displayHold{}}

type displayPowerClient struct {
	helper string
	pause  string
	holds  *displayHolds
}

func NewDisplayPower(helper, directory string) DisplayPower {
	return &displayPowerClient{helper: helper, pause: filepath.Join(directory, "PAUSED"), holds: currentDisplayHolds}
}
func (p *displayPowerClient) Inspect(ctx context.Context) (Desktop, error) {
	driver, err := NewNativeDriver(p.helper)
	if err != nil {
		return Desktop{}, err
	}
	// Existing native metadata inspection only; screenshots still use the
	// configured backend. ScreenAllowed here is not a Peekaboo permission test.
	return driver.Inspect(ctx, 0)
}
func displayCaffeinateArgs(seconds, pid int) []string {
	return []string{"-d", "-i", "-u", "-t", strconv.Itoa(seconds), "-w", strconv.Itoa(pid)}
}
func (p *displayPowerClient) Hold(ctx context.Context, owner string, seconds int) (int64, error) {
	if runtime.GOOS != "darwin" {
		return 0, fault("computer_unsupported", "display wake requires macOS")
	}
	return p.holds.start(ctx, owner, seconds, p.pause, "/usr/bin/caffeinate", displayCaffeinateArgs(seconds, os.Getpid()))
}
func (p *displayPowerClient) Release(owner string) error     { return p.holds.release(owner) }
func (p *displayPowerClient) ActiveUntil(owner string) int64 { return p.holds.activeUntil(owner) }

func (m *displayHolds) start(ctx context.Context, owner string, seconds int, pause, executable string, args []string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if seconds < 1 || seconds > MaxDisplayHoldSeconds {
		return 0, fault("invalid_display_hold", "hold duration outside bounds")
	}
	if err := m.release(owner); err != nil {
		return 0, err
	}
	m.mu.Lock()
	if m.holds[owner] != nil {
		m.mu.Unlock()
		return 0, fault("display_hold_busy", "another preparation for this work is in progress")
	}
	if len(m.holds) >= 16 {
		m.mu.Unlock()
		return 0, fault("display_hold_capacity", "too many active display holds")
	}
	processCtx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds+1)*time.Second)
	cmd := exec.CommandContext(processCtx, executable, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	hold := &displayHold{cancel: cancel, done: make(chan struct{}), until: time.Now().Add(time.Duration(seconds) * time.Second).UnixMilli()}
	if err := cmd.Start(); err != nil {
		cancel()
		m.mu.Unlock()
		return 0, fault("display_wake_failed", "display assertion process could not start")
	}
	m.holds[owner] = hold
	m.mu.Unlock()
	go func() {
		hold.err = cmd.Wait()
		cancel()
		close(hold.done)
		m.mu.Lock()
		if m.holds[owner] == hold {
			delete(m.holds, owner)
		}
		m.mu.Unlock()
	}()
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-hold.done:
				return
			case <-ticker.C:
				if _, err := os.Stat(pause); err == nil || !os.IsNotExist(err) {
					cancel()
					return
				}
			}
		}
	}()
	// Detect immediate command/IOKit assertion errors instead of claiming ready
	// on cmd.Start alone. The following screenshot is the final readiness proof.
	select {
	case <-ctx.Done():
		_ = m.release(owner)
		return 0, ctx.Err()
	case <-hold.done:
		return 0, fault("display_wake_failed", "display assertion process exited before readiness")
	case <-time.After(150 * time.Millisecond):
		return hold.until, nil
	}
}
func (m *displayHolds) release(owner string) error {
	m.mu.Lock()
	h := m.holds[owner]
	m.mu.Unlock()
	if h == nil {
		return nil
	}
	h.cancel()
	select {
	case <-h.done:
		m.mu.Lock()
		if m.holds[owner] == h {
			delete(m.holds, owner)
		}
		m.mu.Unlock()
		return nil
	case <-time.After(2 * time.Second):
		return fault("display_release_unknown", "display assertion exit was not confirmed; its bounded timeout remains active")
	}
}
func (m *displayHolds) activeUntil(owner string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.holds[owner]
	if h == nil {
		return 0
	}
	select {
	case <-h.done:
		return 0
	default:
		return h.until
	}
}
