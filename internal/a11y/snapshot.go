package a11y

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/godbus/dbus/v5"
)

const (
	stChecked    = 4
	stEditable   = 7
	stEnabled    = 8
	stExpanded   = 10
	stFocused    = 12
	stSelected   = 23
	stSensitive  = 24
	stShowing    = 25
	stVisible    = 30
	stExpandable = 9

	maxChildren = 200
	maxValue    = 300
)

type Options struct {
	MaxNodes int
	MaxDepth int
	MaxText  int
}

type Element struct {
	Ref      string `json:"ref"`
	Role     string `json:"role"`
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
	Box      [4]int `json:"box"`
	Disabled bool   `json:"disabled,omitempty"`
	Focused  bool   `json:"focused,omitempty"`
	Checked  bool   `json:"checked,omitempty"`
	Selected bool   `json:"selected,omitempty"`
	Expanded *bool  `json:"expanded,omitempty"`
	Target   Target `json:"-"`
}

type Window struct {
	App      string    `json:"app"`
	Role     string    `json:"role"`
	Name     string    `json:"name"`
	Box      [4]int    `json:"box"`
	Geometry bool      `json:"geometry"`
	Elements []Element `json:"elements"`
	Text     string    `json:"text,omitempty"`
}

type Snapshot struct {
	Windows   []Window `json:"windows"`
	Truncated bool     `json:"truncated,omitempty"`
}

type item struct {
	bus      string
	path     dbus.ObjectPath
	ok       bool
	role     string
	name     string
	value    string
	states   uint64
	action   bool
	edit     bool
	text     bool
	box      [4]int
	hasBox   bool
	children []*item
}

func (it *item) is(s uint) bool { return it.states&(1<<s) != 0 }

func (it *item) showing() bool { return it.is(stShowing) || it.is(stVisible) }

func states(v []uint32) uint64 {
	var s uint64
	if len(v) > 0 {
		s = uint64(v[0])
	}
	if len(v) > 1 {
		s |= uint64(v[1]) << 32
	}
	return s
}

type walker struct {
	c         *Client
	ctx       context.Context
	sem       chan struct{}
	wg        sync.WaitGroup
	count     atomic.Int64
	truncated atomic.Bool
	o         Options
}

func (c *Client) Snapshot(ctx context.Context, o Options) (*Snapshot, error) {
	if o.MaxNodes <= 0 {
		o.MaxNodes = 4000
	}
	if o.MaxDepth <= 0 {
		o.MaxDepth = 60
	}
	if o.MaxText <= 0 {
		o.MaxText = 3000
	}
	var apps []objRef
	if err := c.conn.Object(registry, rootPath).CallWithContext(ctx, ifAcc+".GetChildren", 0).Store(&apps); err != nil {
		return nil, fmt.Errorf("accessibility registry: %w", err)
	}
	w := &walker{c: c, ctx: ctx, sem: make(chan struct{}, 32), o: o}
	roots := make([]*item, len(apps))
	for i, a := range apps {
		roots[i] = &item{bus: a.Bus, path: a.Path}
		w.wg.Add(1)
		go w.visit(roots[i], 0)
	}
	w.wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("accessibility snapshot: %w", err)
	}
	s := build(roots, o.MaxText)
	s.Truncated = w.truncated.Load()
	return s, nil
}

func (w *walker) visit(it *item, depth int) {
	defer w.wg.Done()
	if w.count.Add(1) > int64(w.o.MaxNodes) {
		w.truncated.Store(true)
		return
	}
	w.sem <- struct{}{}
	kids := w.fetch(it, depth)
	<-w.sem
	if len(kids) == 0 {
		return
	}
	it.children = make([]*item, len(kids))
	for i, k := range kids {
		bus := k.Bus
		if bus == "" {
			bus = it.bus
		}
		it.children[i] = &item{bus: bus, path: k.Path}
		w.wg.Add(1)
		go w.visit(it.children[i], depth+1)
	}
}

func (w *walker) fetch(it *item, depth int) []objRef {
	ctx := w.ctx
	o := w.c.conn.Object(it.bus, it.path)
	var props map[string]dbus.Variant
	if err := o.CallWithContext(ctx, ifProps+".GetAll", 0, ifAcc).Store(&props); err != nil {
		return nil
	}
	if err := o.CallWithContext(ctx, ifAcc+".GetRoleName", 0).Store(&it.role); err != nil {
		return nil
	}
	var st []uint32
	o.CallWithContext(ctx, ifAcc+".GetState", 0).Store(&st)
	it.states = states(st)
	if it.role != "application" && !it.showing() {
		return nil
	}
	it.ok = true
	it.name, _ = props["Name"].Value().(string)
	count, _ := props["ChildCount"].Value().(int32)
	var ifaces []string
	o.CallWithContext(ctx, ifAcc+".GetInterfaces", 0).Store(&ifaces)
	comp, value := false, false
	for _, f := range ifaces {
		switch f {
		case ifComp:
			comp = true
		case ifAct:
			it.action = true
		case ifEdit:
			it.edit = true
		case ifText:
			it.text = true
		case ifValue:
			value = true
		}
	}
	if comp {
		var r rect
		if o.CallWithContext(ctx, ifComp+".GetExtents", 0, uint32(0)).Store(&r) == nil {
			it.box, it.hasBox = r.box(), true
		}
	}
	if it.text && it.role != "password text" && (it.edit || textRoles[it.role]) {
		var s string
		if o.CallWithContext(ctx, ifText+".GetText", 0, int32(0), int32(maxValue)).Store(&s) == nil {
			it.value = clean(s)
		}
	}
	if value && it.value == "" {
		var v dbus.Variant
		if o.CallWithContext(ctx, ifProps+".Get", 0, ifValue, "CurrentValue").Store(&v) == nil {
			if f, ok := v.Value().(float64); ok {
				it.value = strconv.FormatFloat(f, 'g', -1, 64)
			}
		}
	}
	if count <= 0 || depth >= w.o.MaxDepth {
		return nil
	}
	if count <= maxChildren {
		var kids []objRef
		o.CallWithContext(ctx, ifAcc+".GetChildren", 0).Store(&kids)
		return kids
	}
	w.truncated.Store(true)
	kids := make([]objRef, 0, maxChildren)
	for i := range maxChildren {
		var k objRef
		if o.CallWithContext(ctx, ifAcc+".GetChildAtIndex", 0, int32(i)).Store(&k) == nil {
			kids = append(kids, k)
		}
	}
	return kids
}

var interactiveRoles = map[string]bool{
	"push button": true, "button": true, "toggle button": true, "check box": true, "radio button": true,
	"menu item": true, "check menu item": true, "radio menu item": true, "menu": true, "combo box": true,
	"entry": true, "password text": true, "text box": true, "search box": true, "spin button": true,
	"slider": true, "link": true, "page tab": true, "list item": true, "table cell": true, "tree item": true,
	"icon": true, "switch": true, "toggle": true,
}

var textRoles = map[string]bool{"text": true, "entry": true, "text box": true, "search box": true, "paragraph": true, "terminal": true, "document text": true, "spin button": true, "combo box": true}

var readRoles = map[string]bool{"label": true, "static": true, "heading": true, "paragraph": true, "text": true, "caption": true, "status bar": true, "tool tip": true, "alert": true, "notification": true, "document text": true, "terminal": true}

func clean(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxValue {
		s = string(r[:maxValue]) + "…"
	}
	return s
}

func (it *item) interactive() bool {
	return it.edit || interactiveRoles[it.role] || (it.action && it.name != "" && !readRoles[it.role])
}

func build(roots []*item, maxText int) *Snapshot {
	s := &Snapshot{Windows: []Window{}}
	n, budget := 0, maxText
	for _, app := range roots {
		if app == nil || !app.ok {
			continue
		}
		for _, win := range app.children {
			if win == nil || !win.ok {
				continue
			}
			wnd := Window{App: app.name, Role: win.role, Name: win.name, Box: win.box, Elements: []Element{}}
			var texts []string
			seen := map[string]bool{}
			var walk func(*item)
			walk = func(it *item) {
				for _, k := range it.children {
					if k == nil || !k.ok {
						continue
					}
					if k.interactive() {
						n++
						e := Element{Ref: "d" + strconv.Itoa(n), Role: k.role, Name: clean(k.name), Value: k.value, Box: k.box,
							Disabled: !k.is(stSensitive) && !k.is(stEnabled), Focused: k.is(stFocused), Checked: k.is(stChecked), Selected: k.is(stSelected) && k.role != "page tab",
							Target: Target{Bus: k.bus, Path: k.path, Role: k.role, Action: k.action, Editable: k.edit && k.is(stEditable)}}
						if k.is(stExpandable) {
							x := k.is(stExpanded)
							e.Expanded = &x
						}
						if !k.hasBox {
							e.Box = [4]int{}
						}
						wnd.Elements = append(wnd.Elements, e)
						seen[e.Name] = true
					} else if readRoles[k.role] {
						t := clean(k.name)
						if t == "" {
							t = k.value
						}
						if t != "" && !seen[t] && budget > 0 {
							seen[t] = true
							texts = append(texts, t)
							budget -= len(t) + 1
						}
					}
					walk(k)
				}
			}
			walk(win)
			wnd.Geometry = geometry(win, wnd.Elements)
			for i := range wnd.Elements {
				wnd.Elements[i].Target.Geometry = wnd.Geometry
			}
			kept := texts[:0]
			for _, t := range texts {
				if !named(wnd.Elements, t) {
					kept = append(kept, t)
				}
			}
			wnd.Text = strings.Join(kept, " · ")
			s.Windows = append(s.Windows, wnd)
		}
	}
	return s
}

func named(els []Element, t string) bool {
	for _, e := range els {
		if e.Name == t {
			return true
		}
	}
	return false
}

func geometry(win *item, els []Element) bool {
	if !win.hasBox || win.box[2] <= 0 || win.box[3] <= 0 {
		return false
	}
	origins := map[[2]int]bool{}
	sized := 0
	for _, e := range els {
		if e.Box[2] > 0 && e.Box[3] > 0 {
			sized++
			origins[[2]int{e.Box[0], e.Box[1]}] = true
		}
	}
	if sized == 0 {
		return false
	}
	return sized == 1 || len(origins) > 1
}

func (s *Snapshot) Refs() map[string]Target {
	out := map[string]Target{}
	for _, w := range s.Windows {
		for _, e := range w.Elements {
			out[e.Ref] = e.Target
		}
	}
	return out
}

func (s *Snapshot) Compact() string {
	var b strings.Builder
	if len(s.Windows) == 0 {
		b.WriteString("no accessible windows. Programs started with desktop_launch show up here when their toolkit supports accessibility (GTK, Qt, Electron); the Agora browser is read with browser_snapshot.\n")
	}
	for _, w := range s.Windows {
		fmt.Fprintf(&b, "window %q (%s, app %s)", w.Name, w.Role, w.App)
		if w.Geometry {
			fmt.Fprintf(&b, " @%d,%d %dx%d", w.Box[0], w.Box[1], w.Box[2], w.Box[3])
		} else {
			b.WriteString(" no reliable geometry: act by ref")
		}
		b.WriteByte('\n')
		for _, e := range w.Elements {
			fmt.Fprintf(&b, "[%s] %s %q", e.Ref, e.Role, e.Name)
			if e.Value != "" && e.Value != e.Name {
				fmt.Fprintf(&b, " value=%q", e.Value)
			}
			for _, f := range []struct {
				on   bool
				name string
			}{{e.Focused, "focused"}, {e.Checked, "checked"}, {e.Selected, "selected"}, {e.Disabled, "disabled"}} {
				if f.on {
					b.WriteString(" " + f.name)
				}
			}
			if e.Expanded != nil {
				if *e.Expanded {
					b.WriteString(" expanded")
				} else {
					b.WriteString(" collapsed")
				}
			}
			if w.Geometry && e.Box[2] > 0 && e.Box[3] > 0 {
				fmt.Fprintf(&b, " @%d,%d %dx%d", e.Box[0], e.Box[1], e.Box[2], e.Box[3])
			}
			b.WriteByte('\n')
		}
		if w.Text != "" {
			b.WriteString("text: " + w.Text + "\n")
		}
	}
	if s.Truncated {
		b.WriteString("(truncated: the tree is larger than the snapshot limit)\n")
	}
	return b.String()
}
