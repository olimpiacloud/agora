package core

import (
	"errors"
	"strings"
	"testing"
)

func TestDNSHint(t *testing.T) {
	r := &Runtime{}
	nav := errors.New("navigate: net::ERR_NAME_NOT_RESOLVED")
	if got := r.dnsHint(nav); got != nav {
		t.Fatalf("without a resolver error the navigation error changed: %v", got)
	}
	r.dnsErr = "no DNS in the sandbox: /etc/resolv.conf inside it lists no nameserver"
	got := r.dnsHint(nav)
	if !errors.Is(got, nav) || !strings.Contains(got.Error(), r.dnsErr) {
		t.Fatalf("navigation error %q does not carry the resolver error", got)
	}
	other := errors.New("navigate: net::ERR_CONNECTION_REFUSED")
	if got := r.dnsHint(other); got != other {
		t.Fatalf("unrelated error changed: %v", got)
	}
	if r.dnsHint(nil) != nil {
		t.Fatal("nil error became non-nil")
	}
}
