package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/olimpiacloud/agora/internal/a11y"
)

func TestDesktopAccessibility(t *testing.T) {
	if _, err := exec.LookPath("zenity"); err != nil {
		t.Skip("zenity missing")
	}
	if _, _, err := a11y.Binaries(); err != nil {
		t.Skip(err.Error())
	}
	h := newH(t)
	ws := h.workspace("a11y")
	_, a := h.cursor(h.admin, map[string]any{"name": "A", "workspace": ws})
	_, b := h.cursor(h.admin, map[string]any{"name": "B", "workspace": ws})
	app := h.do(h.admin, "POST", "/v1/workspaces/"+ws+"/apps", map[string]any{"command": "zenity", "args": []string{"--entry", "--title", "Agora a11y", "--text", "Your name"}})
	logPath := filepath.Join(h.home, "workspaces", ws, "run", app["app"].(map[string]any)["id"].(string)+".log")
	snap := ""
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(snap, `button "OK"`) {
		if time.Now().After(deadline) {
			t.Fatalf("zenity never showed up in the accessibility snapshot:\n%s", snap)
		}
		time.Sleep(200 * time.Millisecond)
		snap = h.do(a, "GET", "/v1/workspaces/"+ws+"/a11y", nil)["snapshot"].(string)
	}
	t.Logf("snapshot:\n%s", snap)
	refOf := func(pattern string) string {
		m := regexp.MustCompile(`(?m)^\[(d\d+)\] ` + pattern).FindStringSubmatch(snap)
		if m == nil {
			t.Fatalf("no element matching %q in:\n%s", pattern, snap)
		}
		return m[1]
	}
	field := refOf(`(text box|text|entry) `)
	ok := refOf(`(push )?button "OK"`)
	var out map[string]any
	if err := b.Do(context.Background(), "POST", "/v1/workspaces/"+ws+"/input", map[string]any{"action": "click", "ref": ok}, &out); err == nil || !strings.Contains(err.Error(), "unknown ref") {
		t.Fatalf("cursor B used cursor A's ref: %v", err)
	}
	h.do(a, "POST", "/v1/workspaces/"+ws+"/input", map[string]any{"action": "fill", "ref": field, "text": "typed through accessibility"})
	res := h.do(a, "POST", "/v1/workspaces/"+ws+"/input", map[string]any{"action": "click", "ref": ok})
	if res["via"] != "accessibility" {
		t.Fatalf("click by ref did not use the accessibility action: %v", res)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		d, _ := os.ReadFile(logPath)
		if strings.Contains(string(d), "typed through accessibility") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("zenity did not print the filled text; log:\n%s", d)
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if err := a.Do(context.Background(), "POST", "/v1/workspaces/"+ws+"/input", map[string]any{"action": "click", "ref": ok}, &out); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("ref of a closed window did not fail as stale: %v", err)
	}
}
