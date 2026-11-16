package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/olimpiacloud/agora/internal/a11y"
	"github.com/olimpiacloud/agora/internal/safefs"
)

const a11ySocket = "home/.xdg-run/at-spi-bus"

type a11yState struct {
	mu     sync.Mutex
	bus    *exec.Cmd
	reg    *exec.Cmd
	exited chan struct{}
	client *a11y.Client
	err    error
	errAt  time.Time
	refs   map[string]map[string]a11y.Target
}

func (r *Runtime) a11yEnv() []string {
	addr, err := r.ensureA11y()
	if err != nil {
		return nil
	}
	return []string{"AT_SPI_BUS_ADDRESS=" + addr, "ACCESSIBILITY_ENABLED=1", "GNOME_ACCESSIBILITY=1", "QT_ACCESSIBILITY=1", "QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1"}
}

func (r *Runtime) a11yUid() int {
	if r.m.uid != 0 {
		return r.m.uid
	}
	return os.Getuid()
}

func (r *Runtime) ensureA11y() (string, error) {
	ax := &r.ax
	ax.mu.Lock()
	defer ax.mu.Unlock()
	base := r.m.wsDir(r.id)
	addr := "unix:path=" + filepath.Join(base, a11ySocket)
	if ax.client != nil && ax.client.Connected() && !closed(ax.exited) {
		return addr, nil
	}
	if ax.err != nil && time.Since(ax.errAt) < time.Minute {
		return "", ax.err
	}
	r.mu.Lock()
	closing := r.closing
	r.mu.Unlock()
	if closing {
		return "", fmt.Errorf("%w: workspace is stopping", ErrState)
	}
	r.stopA11yLocked()
	if err := r.startA11yLocked(base); err != nil {
		r.stopA11yLocked()
		ax.err, ax.errAt = err, time.Now()
		log.Printf("workspace %s: accessibility bus unavailable, apps start without it: %v", r.id, err)
		return "", err
	}
	ax.err = nil
	return addr, nil
}

func closed(ch chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (r *Runtime) startA11yLocked(base string) error {
	ax := &r.ax
	busBin, regBin, err := a11y.Binaries()
	if err != nil {
		return err
	}
	conf := "run/a11y-bus.conf"
	if err := safefs.WriteFileBeneath(base, conf, []byte(a11y.BusConfig(filepath.Join(base, a11ySocket))), 0644, 0, 0); err != nil {
		return err
	}
	env := r.appEnv()
	bus, logf, err := r.startProc(busBin, []string{"--nofork", "--nosyslog", "--config-file=" + filepath.Join(base, conf)}, env, "a11y-bus.log")
	if err != nil {
		return fmt.Errorf("dbus-daemon: %w", err)
	}
	ax.bus = bus
	ax.exited = make(chan struct{})
	go reapHelper(bus, logf, ax.exited)
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := a11y.Dial(base, a11ySocket, r.a11yUid())
		if err == nil {
			ax.client = c
			break
		}
		if closed(ax.exited) || time.Now().After(deadline) {
			return fmt.Errorf("accessibility bus did not come up: %w", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	regEnv := append(env, "AT_SPI_BUS_ADDRESS=unix:path="+filepath.Join(base, a11ySocket))
	reg, rlog, err := r.startProc(regBin, nil, regEnv, "a11y-registry.log")
	if err != nil {
		return fmt.Errorf("at-spi2-registryd: %w", err)
	}
	ax.reg = reg
	go reapHelper(reg, rlog, nil)
	for !ax.client.HasRegistry(context.Background()) {
		if time.Now().After(deadline) {
			return errors.New("at-spi2-registryd did not register")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func reapHelper(cmd *exec.Cmd, logf *os.File, done chan struct{}) {
	cmd.Wait()
	if logf != nil {
		logf.Close()
	}
	if done != nil {
		close(done)
	}
}

func (r *Runtime) stopA11y() {
	r.ax.mu.Lock()
	r.stopA11yLocked()
	r.ax.mu.Unlock()
}

func (r *Runtime) stopA11yLocked() {
	ax := &r.ax
	if ax.client != nil {
		ax.client.Close()
		ax.client = nil
	}
	for _, c := range []*exec.Cmd{ax.reg, ax.bus} {
		if c != nil && c.Process != nil {
			syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
		}
	}
	ax.reg, ax.bus = nil, nil
	ax.refs = nil
}

func (r *Runtime) a11yPids() []int {
	r.ax.mu.Lock()
	defer r.ax.mu.Unlock()
	var out []int
	for _, c := range []*exec.Cmd{r.ax.bus, r.ax.reg} {
		if c != nil && c.Process != nil {
			out = append(out, c.Process.Pid)
		}
	}
	return out
}

func (r *Runtime) a11yClient() *a11y.Client {
	r.ax.mu.Lock()
	defer r.ax.mu.Unlock()
	if r.ax.client == nil || !r.ax.client.Connected() {
		return nil
	}
	return r.ax.client
}

func holderOf(c *Cursor) string {
	if c == nil {
		return ""
	}
	return c.ID
}

func (m *Manager) desktopActor(ctx context.Context, ws, cursorID string) (*Cursor, *Runtime, error) {
	c, err := m.actor(cursorID, "desktop")
	if err != nil {
		return nil, nil, err
	}
	if c != nil && c.Workspace != ws {
		return nil, nil, fmt.Errorf("%w: cursor belongs to workspace %s", ErrForbidden, c.Workspace)
	}
	r, err := m.ensureRuntime(ctx, ws, true)
	if err != nil {
		return nil, nil, err
	}
	r.touch()
	return c, r, nil
}

func (m *Manager) DesktopSnapshot(ctx context.Context, ws, cursorID string, maxText int) (string, error) {
	c, r, err := m.desktopActor(ctx, ws, cursorID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	frozen := r.frozen
	r.mu.Unlock()
	if frozen {
		return "", fmt.Errorf("%w: workspace is frozen", ErrState)
	}
	cl := r.a11yClient()
	if cl == nil {
		return (&a11y.Snapshot{}).Compact(), nil
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	snap, err := cl.Snapshot(sctx, a11y.Options{MaxText: maxText})
	if err != nil {
		return "", err
	}
	r.ax.mu.Lock()
	if r.ax.refs == nil {
		r.ax.refs = map[string]map[string]a11y.Target{}
	}
	r.ax.refs[holderOf(c)] = snap.Refs()
	r.ax.mu.Unlock()
	return snap.Compact(), nil
}

func (r *Runtime) a11yTarget(holder, ref string) (a11y.Target, *a11y.Client, error) {
	r.ax.mu.Lock()
	defer r.ax.mu.Unlock()
	t, ok := r.ax.refs[holder][ref]
	if !ok || r.ax.client == nil {
		return a11y.Target{}, nil, fmt.Errorf("unknown ref %q: take a desktop_snapshot first", ref)
	}
	return t, r.ax.client, nil
}

func (m *Manager) refInput(ctx context.Context, r *Runtime, ws string, c *Cursor, holder string, prio int, req *InputReq) (map[string]any, bool, error) {
	t, cl, err := r.a11yTarget(holderOf(c), req.Ref)
	if err != nil {
		return nil, true, err
	}
	if err := m.Arb.Check(ws, "", holder, prio); err != nil {
		return nil, true, err
	}
	actx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := cl.Check(actx, t); err != nil {
		return nil, true, fmt.Errorf("ref %s is stale (the element is gone or changed): take a new desktop_snapshot", req.Ref)
	}
	done := func(info map[string]any) (map[string]any, bool, error) {
		info["ref"] = req.Ref
		x, y := -1, -1
		if b, err := cl.Box(actx, t); err == nil && t.Geometry && b[2] > 0 && b[3] > 0 {
			x, y = b[0]+b[2]/2, b[1]+b[3]/2
		}
		m.noteAction(c, ws, req.Action, x, y, info)
		return map[string]any{"ok": true, "ref": req.Ref, "via": "accessibility"}, true, nil
	}
	switch req.Action {
	case "fill":
		if err := cl.SetText(actx, t, req.Text); err != nil {
			return nil, true, err
		}
		return done(map[string]any{"chars": len([]rune(req.Text))})
	case "click":
		if req.Button <= 1 && req.Count <= 1 && t.Action {
			name, err := cl.Activate(actx, t)
			if err == nil {
				return done(map[string]any{"a11y_action": name})
			}
			if !errors.Is(err, a11y.ErrNoAction) {
				return nil, true, err
			}
		}
	}
	box, err := cl.Box(actx, t)
	if err != nil || !t.Geometry || box[2] <= 0 || box[3] <= 0 {
		return nil, true, fmt.Errorf("ref %s has no usable position on screen: take a desktop_screenshot and use coordinates", req.Ref)
	}
	req.X, req.Y = box[0]+box[2]/2, box[1]+box[3]/2
	return nil, false, nil
}
