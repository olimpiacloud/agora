package core

import (
	"fmt"
	"log"
	"strings"

	"github.com/olimpiacloud/agora/internal/sandbox"
)

func (r *Runtime) checkResolver(wrap []string) {
	msg := ""
	if err := sandbox.CheckResolver(wrap); err != nil {
		msg = err.Error()
	}
	r.mu.Lock()
	r.dnsErr = msg
	r.mu.Unlock()
	if msg != "" {
		log.Printf("workspace %s: %s", r.id, msg)
		r.m.Bus.Publish("browser.dns_unavailable", r.id, "", map[string]any{"error": msg})
	}
}

func (r *Runtime) resolverError() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dnsErr
}

func (r *Runtime) dnsHint(err error) error {
	if err == nil || !strings.Contains(err.Error(), "ERR_NAME_NOT_RESOLVED") {
		return err
	}
	if msg := r.resolverError(); msg != "" {
		return fmt.Errorf("%w (%s)", err, msg)
	}
	return err
}
