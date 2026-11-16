package a11y

import (
	"strings"
	"testing"
)

func node(role, name string, box [4]int, kids ...*item) *item {
	return &item{ok: true, role: role, name: name, box: box, hasBox: true, states: 1<<stShowing | 1<<stSensitive, children: kids}
}

func TestBuildListsInteractiveElementsAndText(t *testing.T) {
	entry := node("text", "", [4]int{10, 40, 200, 30})
	entry.edit, entry.text, entry.value = true, true, "hello"
	entry.states |= 1<<stEditable | 1<<stFocused
	off := node("push button", "Off", [4]int{10, 80, 80, 30})
	off.states &^= 1 << stSensitive
	win := node("frame", "Editor", [4]int{0, 0, 800, 600},
		node("label", "Title", [4]int{10, 10, 100, 20}),
		node("panel", "", [4]int{0, 0, 800, 600}, entry, off, node("push button", "Save", [4]int{100, 80, 80, 30}, node("label", "Save", [4]int{110, 85, 40, 20}))),
	)
	app := node("application", "editor", [4]int{}, win)
	s := build([]*item{app}, 100)
	if len(s.Windows) != 1 || len(s.Windows[0].Elements) != 3 {
		t.Fatalf("windows: %+v", s.Windows)
	}
	w := s.Windows[0]
	if !w.Geometry || w.Text != "Title" {
		t.Fatalf("geometry %v text %q", w.Geometry, w.Text)
	}
	got := s.Compact()
	for _, want := range []string{`window "Editor" (frame, app editor) @0,0 800x600`, `[d1] text "" value="hello" focused @10,40 200x30`, `[d2] push button "Off" disabled`, `[d3] push button "Save" @100,80 80x30`, "text: Title"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	refs := s.Refs()
	if !refs["d1"].Editable || !refs["d1"].Geometry || refs["d3"].Role != "push button" {
		t.Fatalf("refs: %+v", refs)
	}
}

func TestHiddenSubtreesAndPasswordsStayOut(t *testing.T) {
	hidden := node("push button", "Hidden", [4]int{1, 1, 5, 5})
	hidden.ok = false
	pw := node("password text", "Password", [4]int{5, 5, 50, 20})
	pw.edit = true
	app := node("application", "a", [4]int{}, node("dialog", "Login", [4]int{0, 0, 100, 100}, hidden, pw))
	got := build([]*item{app}, 100).Compact()
	if strings.Contains(got, "Hidden") || strings.Contains(got, "value=") {
		t.Fatalf("leaked hidden element or secret:\n%s", got)
	}
}

func TestGeometryRejectsToolkitsReportingOneOrigin(t *testing.T) {
	win := &item{hasBox: true, box: [4]int{0, 0, 300, 200}}
	same := []Element{{Box: [4]int{0, 0, 120, 44}}, {Box: [4]int{0, 0, 120, 44}}, {Box: [4]int{0, 0, 228, 34}}}
	if geometry(win, same) {
		t.Fatal("all elements at one origin must not count as geometry")
	}
	spread := []Element{{Box: [4]int{0, 0, 120, 44}}, {Box: [4]int{130, 0, 120, 44}}}
	if !geometry(win, spread) {
		t.Fatal("distinct origins are real geometry")
	}
	if geometry(&item{}, spread) {
		t.Fatal("a window without extents has no geometry")
	}
}

func TestPickActionPrefersClick(t *testing.T) {
	if i := pickAction([]string{"menu", "Click"}); i != 1 {
		t.Fatalf("got %d", i)
	}
	if i := pickAction([]string{"custom"}); i != 0 {
		t.Fatalf("got %d", i)
	}
}

func TestEmptySnapshotExplainsItself(t *testing.T) {
	if got := (&Snapshot{}).Compact(); !strings.Contains(got, "desktop_launch") {
		t.Fatalf("got %q", got)
	}
}
