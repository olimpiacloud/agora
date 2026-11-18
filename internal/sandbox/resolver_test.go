package sandbox

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func init() {
	if len(os.Args) > 1 && os.Args[1] == Cmd {
		Main(os.Args[2:])
		os.Exit(0)
	}
}

func TestHelperSeesHostResolver(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	want, err := os.ReadFile(resolvConf)
	if err != nil || !bytes.Contains(want, []byte("nameserver")) {
		t.Skipf("host has no usable %s: %v", resolvConf, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append(Wrap(self, Spec{Uid: 65534, Gid: 65534}), "sh", "-c", "cat "+resolvConf+"; (echo x > "+resolvConf+") 2>/dev/null && echo writable; true")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = Attr()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper: %v: %s", err, out)
	}
	if bytes.Contains(out, []byte("writable")) {
		t.Fatalf("%s is writable inside the sandbox", resolvConf)
	}
	if !bytes.Equal(out, want) {
		t.Fatalf("%s inside the sandbox is %q, want the host's %q", resolvConf, out, want)
	}
}

func TestResolverPath(t *testing.T) {
	root := t.TempDir()
	run := filepath.Join(root, "run")
	write := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, p string) {
		os.Remove(p)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(root, "etc", "resolv.conf")
	hide := []string{run, filepath.Join(root, "var", "lib")}
	write(filepath.Join(run, "systemd", "resolve", "stub-resolv.conf"), "nameserver 127.0.0.53\n")
	write(filepath.Join(run, "flat.conf"), "nameserver 192.0.2.1\n")
	write(filepath.Join(root, "etc", "resolv.conf.real"), "nameserver 192.0.2.2\n")

	link("../run/systemd/resolve/stub-resolv.conf", conf)
	if got, want := resolverPath(conf, hide), filepath.Join(run, "systemd", "resolve"); got != want {
		t.Fatalf("systemd-resolved stub: got %q, want %q", got, want)
	}
	link(filepath.Join(run, "systemd", "resolve", "stub-resolv.conf"), conf)
	if got, want := resolverPath(conf, hide), filepath.Join(run, "systemd", "resolve"); got != want {
		t.Fatalf("absolute link: got %q, want %q", got, want)
	}
	link("../run/flat.conf", conf)
	if got, want := resolverPath(conf, hide), filepath.Join(run, "flat.conf"); got != want {
		t.Fatalf("file directly in a hidden directory: got %q, want only the file %q", got, want)
	}
	link("resolv.conf.real", conf)
	if got := resolverPath(conf, hide); got != "" {
		t.Fatalf("link inside /etc: got %q, want nothing to bind", got)
	}
	os.Remove(conf)
	write(conf, "nameserver 192.0.2.3\n")
	if got := resolverPath(conf, hide); got != "" {
		t.Fatalf("regular file: got %q, want nothing to bind", got)
	}
	link("../run/missing.conf", conf)
	if got := resolverPath(conf, hide); got != "" {
		t.Fatalf("dangling link: got %q, want nothing to bind", got)
	}
}

func TestCheckResolver(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if b, err := os.ReadFile(resolvConf); err != nil || !hasNameserver(b) {
		t.Skipf("host has no usable %s: %v", resolvConf, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckResolver(Wrap(self, Spec{Uid: 65534, Gid: 65534})); err != nil {
		t.Fatal(err)
	}
}

func TestHasNameserver(t *testing.T) {
	for in, want := range map[string]bool{
		"nameserver 127.0.0.53\noptions edns0\n": true,
		"# comment\n  nameserver\t192.0.2.1\n":   true,
		"search example.com\n":                   false,
		"# nameserver 192.0.2.1\nnameserver\n":   false,
		"":                                       false,
		"cat: /etc/resolv.conf: No such file\n":  false,
	} {
		if got := hasNameserver([]byte(in)); got != want {
			t.Errorf("hasNameserver(%q) = %v, want %v", in, got, want)
		}
	}
}
