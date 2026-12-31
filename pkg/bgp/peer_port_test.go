package bgp

import (
	"net/netip"
	"testing"
)

func TestPeerPort(t *testing.T) {
	var b Server
	b.storePeerPort("192.0.2.10", 10179)
	b.storePeerPort("", 10179)

	if got := b.PeerPort(netip.MustParseAddr("192.0.2.10")); got != 10179 {
		t.Fatalf("configured peer port = %d, want 10179", got)
	}
	if got := b.PeerPort(netip.MustParseAddr("::ffff:192.0.2.10")); got != 10179 {
		t.Fatalf("IPv4-mapped peer port = %d, want 10179", got)
	}
	if got := b.PeerPort(netip.MustParseAddr("192.0.2.11")); got != defaultBGPPort {
		t.Fatalf("unknown peer port = %d, want %d", got, defaultBGPPort)
	}
}
