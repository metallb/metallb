// SPDX-License-Identifier:Apache-2.0

package layer2

import (
	"net"
	"testing"

	"github.com/mdlayher/ndp"
)

func TestNDPClientUnwatchWithoutWatchDoesNotUnderflow(t *testing.T) {
	ip := net.ParseIP("2001:db8::1")
	group, err := ndp.SolicitedNodeMulticast(ip)
	if err != nil {
		t.Fatalf("SolicitedNodeMulticast: %v", err)
	}

	c := &ndpClient{
		solicitedNodeGroups: map[string]int64{},
	}

	if err := c.Unwatch(ip); err != nil {
		t.Fatalf("Unwatch returned unexpected error: %v", err)
	}
	if got := c.solicitedNodeGroups[group.String()]; got != 0 {
		t.Fatalf("solicitedNodeGroups[%s] = %d, want 0", group, got)
	}
}

func TestNDPClientUnwatchDecrementsSharedRefcount(t *testing.T) {
	ip := net.ParseIP("2001:db8::2")
	group, err := ndp.SolicitedNodeMulticast(ip)
	if err != nil {
		t.Fatalf("SolicitedNodeMulticast: %v", err)
	}

	c := &ndpClient{
		solicitedNodeGroups: map[string]int64{
			group.String(): 2,
		},
	}

	if err := c.Unwatch(ip); err != nil {
		t.Fatalf("Unwatch returned unexpected error: %v", err)
	}
	if got := c.solicitedNodeGroups[group.String()]; got != 1 {
		t.Fatalf("solicitedNodeGroups[%s] = %d, want 1", group, got)
	}
}
