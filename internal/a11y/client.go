package a11y

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/olimpiacloud/agora/internal/safefs"
	"golang.org/x/sys/unix"
)

const (
	ifAcc    = "org.a11y.atspi.Accessible"
	ifComp   = "org.a11y.atspi.Component"
	ifText   = "org.a11y.atspi.Text"
	ifEdit   = "org.a11y.atspi.EditableText"
	ifAct    = "org.a11y.atspi.Action"
	ifValue  = "org.a11y.atspi.Value"
	ifProps  = "org.freedesktop.DBus.Properties"
	registry = "org.a11y.atspi.Registry"
	rootPath = dbus.ObjectPath("/org/a11y/atspi/accessible/root")
)

var (
	ErrStale    = errors.New("stale ref")
	ErrNoAction = errors.New("element has no action")
)

var registryPaths = []string{
	"/usr/libexec/at-spi2-registryd",
	"/usr/lib/at-spi2-core/at-spi2-registryd",
	"/usr/libexec/at-spi2/at-spi2-registryd",
	"/usr/lib/at-spi2/at-spi2-registryd",
}

func Binaries() (bus, reg string, err error) {
	bus, err = exec.LookPath("dbus-daemon")
	if err != nil {
		return "", "", fmt.Errorf("dbus-daemon not found: %w", err)
	}
	for _, p := range registryPaths {
		if st, err := lookExec(p); err == nil && st {
			return bus, p, nil
		}
	}
	return "", "", errors.New("at-spi2-registryd not found (install at-spi2-core)")
}

func lookExec(p string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		return false, err
	}
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&0111 != 0, nil
}

func BusConfig(socket string) string {
	return `<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN" "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>accessibility</type>
  <listen>unix:path=` + socket + `</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow user="root"/>
    <allow send_destination="*"/>
    <allow receive_type="method_call"/>
    <allow receive_type="method_return"/>
    <allow receive_type="error"/>
    <allow receive_type="signal"/>
    <allow own="*"/>
  </policy>
  <limit name="max_message_size">67108864</limit>
  <limit name="reply_timeout">30000</limit>
</busconfig>
`
}

type Client struct {
	conn *dbus.Conn
}

func Dial(base, rel string, uid int) (*Client, error) {
	f, err := safefs.OpenBeneath(base, rel, unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK || int(st.Uid) != uid {
		return nil, fmt.Errorf("%w: %s is not a socket owned by uid %d", safefs.ErrUnsafe, rel, uid)
	}
	conn, err := dbus.Connect(fmt.Sprintf("unix:path=/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn}, nil
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) Connected() bool { return c.conn.Connected() }

func (c *Client) HasRegistry(ctx context.Context) bool {
	var ok bool
	err := c.conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, registry).Store(&ok)
	return err == nil && ok
}

type objRef struct {
	Bus  string
	Path dbus.ObjectPath
}

type Target struct {
	Bus      string
	Path     dbus.ObjectPath
	Role     string
	Action   bool
	Editable bool
	Geometry bool
}

func (c *Client) obj(t Target) dbus.BusObject { return c.conn.Object(t.Bus, t.Path) }

func (c *Client) Check(ctx context.Context, t Target) error {
	var role string
	if err := c.obj(t).CallWithContext(ctx, ifAcc+".GetRoleName", 0).Store(&role); err != nil || role != t.Role {
		return ErrStale
	}
	return nil
}

var preferredActions = []string{"click", "press", "activate", "toggle", "jump", "open", "select", "switch", "expand or contract"}

func pickAction(names []string) int {
	for _, want := range preferredActions {
		for i, n := range names {
			if strings.EqualFold(strings.TrimSpace(n), want) {
				return i
			}
		}
	}
	return 0
}

func (c *Client) Activate(ctx context.Context, t Target) (string, error) {
	o := c.obj(t)
	var n int32
	if err := o.CallWithContext(ctx, ifProps+".Get", 0, ifAct, "NActions").Store(&n); err != nil || n <= 0 {
		return "", ErrNoAction
	}
	names := make([]string, n)
	for i := range names {
		o.CallWithContext(ctx, ifAct+".GetName", 0, int32(i)).Store(&names[i])
	}
	i := pickAction(names)
	var ok bool
	if err := o.CallWithContext(ctx, ifAct+".DoAction", 0, int32(i)).Store(&ok); err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("action %q was refused", names[i])
	}
	return names[i], nil
}

func (c *Client) SetText(ctx context.Context, t Target, text string) error {
	if !t.Editable {
		return errors.New("element is not editable text; click it and use desktop_type")
	}
	var ok bool
	if err := c.obj(t).CallWithContext(ctx, ifEdit+".SetTextContents", 0, text).Store(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("the application refused the new text")
	}
	return nil
}

func (c *Client) Box(ctx context.Context, t Target) ([4]int, error) {
	var r rect
	if err := c.obj(t).CallWithContext(ctx, ifComp+".GetExtents", 0, uint32(0)).Store(&r); err != nil {
		return [4]int{}, err
	}
	return r.box(), nil
}

type rect struct{ X, Y, W, H int32 }

func (r rect) box() [4]int { return [4]int{int(r.X), int(r.Y), int(r.W), int(r.H)} }
