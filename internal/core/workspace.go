package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/olimpiacloud/agora/internal/browser"
	"github.com/olimpiacloud/agora/internal/sandbox"
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type CreateWorkspaceReq struct {
	Name      string            `json:"name"`
	Owner     string            `json:"owner,omitempty"`
	OwnerRoot string            `json:"-"`
	Config    WorkspaceConfig   `json:"config"`
	Start     bool              `json:"start,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

func (m *Manager) CreateWorkspace(ctx context.Context, req CreateWorkspaceReq) (*Workspace, error) {
	if len(req.Name) > maxNameBytes {
		return nil, fmt.Errorf("name is limited to %d bytes", maxNameBytes)
	}
	if err := checkLabels(req.Labels); err != nil {
		return nil, err
	}
	id := NewID("ws")
	if req.Name == "" {
		req.Name = id
	}
	if req.Config.Width == 0 {
		req.Config.Width, req.Config.Height = m.cfg.Width, m.cfg.Height
	}
	if req.Config.Width > 3840 || req.Config.Height > 2160 || req.Config.Width < 320 || req.Config.Height < 240 {
		return nil, fmt.Errorf("resolution out of range")
	}
	if req.Config.Layout == "" {
		req.Config.Layout = "tile"
	}
	if req.Config.IdleAfter.Duration < 0 || req.Config.SuspendAfter.Duration < 0 || req.Config.TTL.Duration < 0 {
		return nil, fmt.Errorf("idle_after, suspend_after and ttl must not be negative")
	}
	if req.Config.IdleAfter.Duration == 0 {
		req.Config.IdleAfter.Duration = m.cfg.IdleAfter
	}
	if req.Config.SuspendAfter.Duration == 0 {
		req.Config.SuspendAfter.Duration = m.cfg.SuspendAfter
	}
	if req.Config.Profile == "" {
		req.Config.Profile = id
	}
	if !nameRe.MatchString(req.Config.Profile) {
		return nil, fmt.Errorf("invalid profile name %q", req.Config.Profile)
	}
	if _, err := browser.WebGLArgs(req.Config.WebGL); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	w := &Workspace{ID: id, Name: req.Name, State: StateCreated, Config: req.Config, Owner: req.Owner, OwnerRoot: req.OwnerRoot, Created: now, Updated: now, LastActive: now, Labels: req.Labels}
	m.mu.Lock()
	m.ws[id] = w
	m.saveWS(w)
	m.mu.Unlock()
	m.Bus.Publish("workspace.created", id, req.Owner, map[string]any{"name": w.Name, "profile": w.Config.Profile})
	if req.Start {
		if _, err := m.ensureRuntime(ctx, id, true); err != nil {
			return w, err
		}
	}
	return m.GetWorkspace(id)
}

func (m *Manager) GetWorkspace(id string) (*Workspace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.ws[id]
	if w == nil {
		return nil, ErrNotFound
	}
	cp := *w
	return &cp, nil
}

type WorkspaceView struct {
	Workspace
	Display   string          `json:"display,omitempty"`
	Browser   bool            `json:"browser"`
	Viewers   int             `json:"viewers"`
	Seats     int             `json:"seats"`
	Processes int             `json:"processes"`
	Cursors   int             `json:"cursors"`
	Stream    any             `json:"stream,omitempty"`
	Usage     *WorkspaceUsage `json:"usage,omitempty"`
	Locks     []Lock          `json:"locks"`
	DNSError  string          `json:"dns_error,omitempty"`
}

func (m *Manager) ViewWorkspace(id string) (*WorkspaceView, error) {
	w, err := m.GetWorkspace(id)
	if err != nil {
		return nil, err
	}
	v := &WorkspaceView{Workspace: *w, Locks: m.Arb.List(id)}
	m.mu.Lock()
	v.Usage = m.usage[id]
	m.mu.Unlock()
	m.mu.Lock()
	for _, c := range m.cursors {
		if c.Workspace == id && !c.Status.Terminal() {
			v.Cursors++
		}
	}
	r := m.rt[id]
	m.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		if r.display != nil {
			v.Display = r.display.Name()
		}
		v.Viewers = len(r.viewers)
		v.Seats = len(r.seats)
		v.Processes = len(r.procs)
		eng := r.engine
		r.mu.Unlock()
		if eng != nil {
			v.Stream = eng.Stats()
		}
		r.brMu.Lock()
		v.Browser = r.browser != nil
		r.brMu.Unlock()
		v.DNSError = r.resolverError()
	}
	return v, nil
}

func (m *Manager) ListWorkspaces() []*WorkspaceView {
	m.mu.Lock()
	ids := make([]string, 0, len(m.ws))
	for id := range m.ws {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	out := []*WorkspaceView{}
	for _, id := range ids {
		if v, err := m.ViewWorkspace(id); err == nil {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

func (m *Manager) Start(ctx context.Context, id string) error {
	_, err := m.ensureRuntime(ctx, id, true)
	return err
}

func (m *Manager) Checkpoint(ctx context.Context, id, reason string, snapshot bool) (*Checkpoint, error) {
	l := m.wsLock(id)
	l.Lock()
	defer l.Unlock()
	return m.checkpointLocked(ctx, id, reason, snapshot)
}

func (m *Manager) checkpointLocked(ctx context.Context, id, reason string, snapshot bool) (*Checkpoint, error) {
	w, err := m.GetWorkspace(id)
	if err != nil {
		return nil, err
	}
	cp := &Checkpoint{ID: NewID("ckpt"), Time: time.Now().UTC(), Reason: reason, Layout: w.Config.Layout, Width: w.Config.Width, Height: w.Config.Height, Apps: []AppSpec{}, Tabs: []TabRecord{}}
	r := m.runtime(id)
	if r != nil {
		cp.Tabs = r.currentTabs()
		r.mu.Lock()
		for _, p := range r.procs {
			if p.App.Restore {
				cp.Apps = append(cp.Apps, p.App)
			}
		}
		frozen := r.frozen
		d := r.display
		r.mu.Unlock()
		if d != nil && !frozen {
			if ws, err := d.Windows(); err == nil {
				cp.Windows = len(ws)
			}
		}
		if snapshot {
			dst := filepath.Join(m.cfg.Home, "checkpoints", id, cp.ID)
			if err := m.snapshotProfile(r, w.Config.Profile, dst); err != nil {
				return nil, err
			}
			cp.Snapshot = dst
		}
	} else if w.Checkpoint != nil {
		cp.Tabs = w.Checkpoint.Tabs
		cp.Apps = w.Checkpoint.Apps
	}
	m.mu.Lock()
	for _, c := range m.cursors {
		if c.Workspace == id && !c.Status.Terminal() {
			cp.Cursors = append(cp.Cursors, c.ID)
		}
	}
	if ww := m.ws[id]; ww != nil {
		ww.Checkpoint = cp
		m.saveWS(ww)
	}
	m.mu.Unlock()
	os.MkdirAll(filepath.Join(m.cfg.Home, "checkpoints", id), 0700)
	b, _ := json.MarshalIndent(cp, "", "  ")
	os.WriteFile(filepath.Join(m.cfg.Home, "checkpoints", id, cp.ID+".json"), b, 0600)
	pruneCheckpoints(filepath.Join(m.cfg.Home, "checkpoints", id), keepCheckpoints)
	m.Bus.Publish("workspace.checkpoint", id, "", map[string]any{"checkpoint": cp.ID, "tabs": len(cp.Tabs), "apps": len(cp.Apps), "snapshot": cp.Snapshot != "", "reason": reason})
	return cp, nil
}

const keepCheckpoints = 20

func pruneCheckpoints(dir string, keep int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	snap := map[string]bool{}
	for _, e := range ents {
		if e.IsDir() {
			snap[e.Name()] = true
		}
	}
	var files []os.DirEntry
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if ok && !e.IsDir() && !snap[name] {
			files = append(files, e)
		}
	}
	if len(files) <= keep {
		return
	}
	type ckpt struct {
		name string
		t    time.Time
	}
	all := make([]ckpt, 0, len(files))
	for _, e := range files {
		c := ckpt{name: e.Name()}
		var v struct {
			Time time.Time `json:"time"`
		}
		if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil && json.Unmarshal(b, &v) == nil && !v.Time.IsZero() {
			c.t = v.Time
		} else if fi, err := e.Info(); err == nil {
			c.t = fi.ModTime()
		}
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.After(all[j].t) })
	for _, c := range all[keep:] {
		os.Remove(filepath.Join(dir, c.name))
	}
}

func (m *Manager) snapshotProfile(r *Runtime, profile, dst string) error {
	src := m.profileDir(profile)
	if _, err := os.Stat(src); err != nil {
		return nil
	}
	var pids []int
	frozen := false
	if r != nil {
		r.mu.Lock()
		frozen = r.frozen
		r.mu.Unlock()
	}
	if r != nil && !frozen {
		r.brMu.Lock()
		if r.browser != nil {
			pids = Descendants([]int{r.browser.Pid()})
		}
		r.brMu.Unlock()
	}
	if len(pids) > 0 {
		SignalTree(pids, syscall.SIGSTOP)
		defer SignalTree(pids, syscall.SIGCONT)
	}
	os.MkdirAll(filepath.Dir(dst), 0700)
	out, err := exec.Command("cp", "-a", "--reflink=auto", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("snapshot: %v %s", err, out)
	}
	for _, f := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		os.Remove(filepath.Join(dst, f))
	}
	return nil
}

func (m *Manager) Suspend(ctx context.Context, id, reason string) error {
	l := m.wsLock(id)
	l.Lock()
	defer l.Unlock()
	return m.suspendLocked(ctx, id, reason)
}

func (m *Manager) suspendIfIdle(ctx context.Context, id string, r *Runtime, threshold time.Duration, reason string) error {
	defer func() {
		r.mu.Lock()
		r.suspending = false
		r.mu.Unlock()
	}()
	l := m.wsLock(id)
	l.Lock()
	defer l.Unlock()
	if m.runtime(id) != r {
		return nil
	}
	r.mu.Lock()
	recent := time.Since(r.activity) < threshold
	r.mu.Unlock()
	if recent {
		return nil
	}
	return m.suspendLocked(ctx, id, reason)
}

func (r *Runtime) claimSuspend() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.suspending || r.closing {
		return false
	}
	r.suspending = true
	return true
}

func (m *Manager) suspendLocked(ctx context.Context, id, reason string) error {
	w, err := m.GetWorkspace(id)
	if err != nil {
		return err
	}
	if w.State == StateDestroyed {
		return fmt.Errorf("%w: workspace is destroyed", ErrState)
	}
	m.shots.drop(id)
	r := m.runtime(id)
	if r == nil {
		if w.State == StateCreated {
			return nil
		}
		m.setState(id, StateSuspended, reason)
		return nil
	}
	r.thaw()
	if _, err := m.checkpointLocked(ctx, id, "suspend:"+reason, false); err != nil {
		return err
	}
	r.shutdown(ctx)
	m.mu.Lock()
	delete(m.rt, id)
	delete(m.usage, id)
	delete(m.cpuPrev, id)
	m.mu.Unlock()
	if m.cg != nil {
		m.cg.Remove(id)
	}
	m.setState(id, StateSuspended, reason)
	m.Bus.CloseLog(id)
	return nil
}

func (m *Manager) Resume(ctx context.Context, id string) error {
	if _, err := m.ensureRuntime(ctx, id, true); err != nil {
		return err
	}
	m.Bus.Publish("workspace.resumed", id, "", nil)
	return nil
}

func (m *Manager) Freeze(ctx context.Context, id string) error {
	l := m.wsLock(id)
	l.Lock()
	defer l.Unlock()
	r := m.runtime(id)
	if r == nil {
		return ErrState
	}
	return m.freezeLocked(id, r)
}

func (m *Manager) freezeIfIdle(id string, r *Runtime, threshold time.Duration) error {
	l := m.wsLock(id)
	l.Lock()
	defer l.Unlock()
	if m.runtime(id) != r {
		return nil
	}
	r.mu.Lock()
	skip := r.closing || !r.idle || time.Since(r.activity) < threshold
	r.mu.Unlock()
	if skip {
		return nil
	}
	return m.freezeLocked(id, r)
}

func (m *Manager) freezeLocked(id string, r *Runtime) error {
	if err := r.freeze(); err != nil {
		return err
	}
	m.setState(id, StateFrozen, "freeze")
	return nil
}

func (m *Manager) Thaw(ctx context.Context, id string) error {
	_, err := m.ensureRuntime(ctx, id, false)
	return err
}

func (m *Manager) Fork(ctx context.Context, id, name string) (*Workspace, error) {
	return m.ForkAs(ctx, id, name, "", "")
}

func (m *Manager) ForkAs(ctx context.Context, id, name, owner, ownerRoot string) (*Workspace, error) {
	src, err := m.GetWorkspace(id)
	if err != nil {
		return nil, err
	}
	nid := NewID("ws")
	cfg := src.Config
	cfg.Profile = nid
	l := m.wsLock(id)
	l.Lock()
	r := m.runtime(id)
	var tabs []TabRecord
	if r != nil {
		for _, t := range r.currentTabs() {
			tabs = append(tabs, TabRecord{URL: t.URL, Title: t.Title})
		}
	}
	err = m.snapshotProfile(r, src.Config.Profile, m.profileDir(nid))
	l.Unlock()
	if err != nil {
		return nil, err
	}
	m.chownApps(m.profileDir(nid))
	srcHome := filepath.Join(m.wsDir(id), "home")
	if _, err := os.Stat(srcHome); err == nil {
		os.MkdirAll(m.wsDir(nid), 0711)
		exec.Command("cp", "-a", "--reflink=auto", srcHome, filepath.Join(m.wsDir(nid), "home")).Run()
	}
	if name == "" {
		name = src.Name + "-fork"
	}
	if owner == "" {
		owner, ownerRoot = src.Owner, src.OwnerRoot
	}
	now := time.Now().UTC()
	w := &Workspace{ID: nid, Name: name, State: StateCreated, Config: cfg, Owner: owner, OwnerRoot: ownerRoot, ForkOf: id, Created: now, Updated: now, LastActive: now}
	if r == nil && src.Checkpoint != nil {
		for _, t := range src.Checkpoint.Tabs {
			tabs = append(tabs, TabRecord{URL: t.URL, Title: t.Title})
		}
	}
	if len(tabs) > 0 {
		w.Checkpoint = &Checkpoint{ID: NewID("ckpt"), Time: now, Reason: "fork", Tabs: tabs}
	}
	m.mu.Lock()
	m.ws[nid] = w
	m.saveWS(w)
	m.mu.Unlock()
	m.Bus.Publish("workspace.forked", nid, "", map[string]any{"from": id})
	return w, nil
}

func (m *Manager) Snapshots(id string) int {
	ents, _ := os.ReadDir(filepath.Join(m.cfg.Home, "checkpoints", id))
	n := 0
	for _, e := range ents {
		if e.IsDir() {
			n++
		}
	}
	return n
}

func (m *Manager) Destroy(ctx context.Context, id string, purge bool) error {
	l := m.wsLock(id)
	l.Lock()
	defer l.Unlock()
	w, err := m.GetWorkspace(id)
	if err != nil {
		return err
	}
	if w.State == StateDestroyed && !purge {
		return nil
	}
	if r := m.runtime(id); r != nil {
		r.shutdown(ctx)
		m.mu.Lock()
		delete(m.rt, id)
		delete(m.cpuPrev, id)
		m.mu.Unlock()
		if m.cg != nil {
			m.cg.Remove(id)
		}
	}
	m.mu.Lock()
	var cancel []string
	for _, c := range m.cursors {
		if c.Workspace == id && !c.Status.Terminal() {
			cancel = append(cancel, c.ID)
		}
	}
	m.mu.Unlock()
	for _, c := range cancel {
		m.CancelCursor(c, "workspace destroyed", true)
	}
	m.Arb.Clear(id)
	m.dropBoard(id)
	m.shots.drop(id)
	if purge {
		shared := false
		m.mu.Lock()
		for oid, o := range m.ws {
			if oid != id && o.Config.Profile == w.Config.Profile && o.State != StateDestroyed {
				shared = true
			}
		}
		m.mu.Unlock()
		if !shared {
			os.RemoveAll(m.profileDir(w.Config.Profile))
		}
		os.RemoveAll(m.wsDir(id))
		os.RemoveAll(filepath.Join(m.cfg.Home, "checkpoints", id))
		m.mu.Lock()
		delete(m.ws, id)
		delete(m.usage, id)
		m.mu.Unlock()
		m.store.Delete("workspaces", id)
	} else {
		m.setState(id, StateDestroyed, "destroy")
		m.mu.Lock()
		delete(m.usage, id)
		m.mu.Unlock()
	}
	m.Bus.Publish("workspace.destroyed", id, "", map[string]any{"purged": purge})
	if purge {
		m.Bus.RemoveLog(id)
	} else {
		m.Bus.CloseLog(id)
	}
	return nil
}

func resizeAllowed(w, h, maxW, maxH int) error {
	if w < 320 || h < 240 || w > maxW || h > maxH {
		return fmt.Errorf("size must be between 320x240 and %dx%d", maxW, maxH)
	}
	return nil
}

func (m *Manager) Resize(ctx context.Context, id string, w, h int) error {
	if err := resizeAllowed(w, h, 3840, 2160); err != nil {
		return err
	}
	r, err := m.ensureRuntime(ctx, id, true)
	if err != nil {
		return err
	}
	r.mu.Lock()
	d, wm := r.display, r.wm
	r.mu.Unlock()
	if d == nil {
		return ErrState
	}
	if err := resizeAllowed(w, h, d.MaxWidth, d.MaxHeight); err != nil {
		return err
	}
	if err := d.SetSize(w, h); err != nil {
		return err
	}
	if wm != nil {
		wm.ScreenChanged()
	}
	m.mu.Lock()
	if ws := m.ws[id]; ws != nil {
		ws.Config.Width, ws.Config.Height = w, h
		m.saveWS(ws)
	}
	m.mu.Unlock()
	r.mu.Lock()
	eng := r.engine
	r.mu.Unlock()
	if eng != nil {
		eng.RequestKeyframe()
	}
	m.Bus.Publish("desktop.resized", id, "", map[string]any{"width": w, "height": h})
	return nil
}

func (m *Manager) SetLayout(ctx context.Context, id, layout string) error {
	r, err := m.ensureRuntime(ctx, id, true)
	if err != nil {
		return err
	}
	r.mu.Lock()
	wm := r.wm
	r.mu.Unlock()
	if wm == nil {
		return ErrState
	}
	wm.SetLayout(x11Layout(layout))
	m.mu.Lock()
	if ws := m.ws[id]; ws != nil {
		ws.Config.Layout = layout
		m.saveWS(ws)
	}
	m.mu.Unlock()
	return nil
}

func checkAppID(id string) error {
	if id != "" && !nameRe.MatchString(id) {
		return fmt.Errorf("invalid app id %q", id)
	}
	return nil
}

func (m *Manager) LaunchApp(ctx context.Context, id string, spec AppSpec) (*Proc, error) {
	if err := checkAppID(spec.ID); err != nil {
		return nil, err
	}
	r, err := m.ensureRuntime(ctx, id, true)
	if err != nil {
		return nil, err
	}
	r.touch()
	return r.launch(spec)
}

func (r *Runtime) startProc(command string, args, env []string, logName string) (*exec.Cmd, *os.File, error) {
	cmd := exec.Command(command, args...)
	attr := &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	r.m.mu.Lock()
	sandboxed := r.m.ws[r.id] != nil && r.m.ws[r.id].Config.Sandbox
	r.m.mu.Unlock()
	if sandboxed {
		wrap, err := r.sandboxWrap()
		if err != nil {
			return nil, nil, err
		}
		cmd = exec.Command(wrap[0], append(append(wrap[1:], command), args...)...)
		attr = sandbox.Attr()
	} else if r.m.uid != 0 {
		attr.Credential = &syscall.Credential{Uid: uint32(r.m.uid), Gid: uint32(r.m.gid)}
	}
	cmd.Env = env
	cmd.Dir = filepath.Join(r.m.wsDir(r.id), "home")
	cgfd, release := r.cgroupFD()
	defer release()
	if cgfd > 0 {
		attr.UseCgroupFD = true
		attr.CgroupFD = cgfd
	}
	cmd.SysProcAttr = attr
	logf, _ := os.OpenFile(filepath.Join(r.m.wsDir(r.id), "run", logName), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		if logf != nil {
			logf.Close()
		}
		return nil, nil, err
	}
	if sandboxed {
		sandbox.WaitSignals(cmd.Process.Pid, 2*time.Second)
	}
	return cmd, logf, nil
}

func (r *Runtime) launch(spec AppSpec) (*Proc, error) {
	if err := checkAppID(spec.ID); err != nil {
		return nil, err
	}
	if spec.ID == "" {
		spec.ID = NewID("app")
	}
	r.mu.Lock()
	closing := r.closing
	r.mu.Unlock()
	if closing {
		return nil, fmt.Errorf("%w: workspace is stopping", ErrState)
	}
	cmd, logf, err := r.startProc(spec.Command, spec.Args, append(r.appEnv(), r.a11yEnv()...), spec.ID+".log")
	if err != nil {
		return nil, err
	}
	p := &Proc{Pid: cmd.Process.Pid, App: spec, Started: time.Now(), cmd: cmd, done: make(chan struct{})}
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		syscall.Kill(-p.Pid, syscall.SIGKILL)
		cmd.Process.Kill()
		cmd.Wait()
		if logf != nil {
			logf.Close()
		}
		return nil, fmt.Errorf("%w: workspace is stopping", ErrState)
	}
	r.procs[p.Pid] = p
	r.mu.Unlock()
	r.m.Bus.Publish("process.started", r.id, spec.Owner, map[string]any{"pid": p.Pid, "command": spec.Command, "app": spec.ID})
	started := *p
	go func() {
		err := cmd.Wait()
		if logf != nil {
			logf.Close()
		}
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		r.mu.Lock()
		p.Exit = &code
		r.mu.Unlock()
		close(p.done)
		r.mu.Lock()
		delete(r.procs, p.Pid)
		r.mu.Unlock()
		r.m.Bus.Publish("process.exited", r.id, spec.Owner, map[string]any{"pid": p.Pid, "command": spec.Command, "code": code, "app": spec.ID})
	}()
	return &started, nil
}

func (m *Manager) Processes(id string) []Proc {
	r := m.runtime(id)
	out := []Proc{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.procs {
		out = append(out, *p)
	}
	return out
}

func (m *Manager) KillProcess(id string, pid int) error {
	r := m.runtime(id)
	if r == nil {
		return ErrNotFound
	}
	r.mu.Lock()
	p := r.procs[pid]
	r.mu.Unlock()
	if p == nil {
		return ErrNotFound
	}
	return syscall.Kill(-pid, syscall.SIGTERM)
}

func (m *Manager) ProcessOwner(id string, pid int) (string, error) {
	r := m.runtime(id)
	if r == nil {
		return "", ErrNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.procs[pid]
	if p == nil {
		return "", ErrNotFound
	}
	return p.App.Owner, nil
}
