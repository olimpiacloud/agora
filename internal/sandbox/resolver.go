package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func CheckResolver(wrap []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	argv := append(append([]string{}, wrap...), "cat", resolvConf)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = Attr()
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("no DNS in the sandbox: %s is not readable inside it (%v: %s)", resolvConf, err, strings.TrimSpace(stderr.String()))
	}
	if !hasNameserver(out.Bytes()) {
		return errors.New("no DNS in the sandbox: " + resolvConf + " inside it lists no nameserver")
	}
	return nil
}

func hasNameserver(b []byte) bool {
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "nameserver" {
			return true
		}
	}
	return false
}
