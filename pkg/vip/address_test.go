package vip

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/vishvananda/netlink"

	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/kube-vip/kube-vip/pkg/networkinterface"
)

func TestNewConfigTagsStaticAndUpdatedAddresses(t *testing.T) {
	const protocol = 248
	networks, err := NewConfig("192.0.2.10", "lo", false, "32", false, "", false, false, 0, 0, protocol,
		"", "", "", false, 0, false, networkinterface.NewManager(), false, false)
	if err != nil {
		t.Fatalf("NewConfig() error = %v", err)
	}
	configured, ok := networks[0].(*network)
	if !ok {
		t.Fatalf("network type = %T, want *network", networks[0])
	}
	if configured.address.Protocol != protocol {
		t.Fatalf("static address protocol = %d, want %d", configured.address.Protocol, protocol)
	}
	if err := configured.SetIP("192.0.2.11"); err != nil {
		t.Fatalf("SetIP() error = %v", err)
	}
	if configured.address.Protocol != protocol {
		t.Fatalf("updated address protocol = %d, want %d", configured.address.Protocol, protocol)
	}
}

func TestShouldSkipDAD(t *testing.T) {
	cases := []struct {
		name     string
		dadSkip  bool
		override bool
		want     bool
	}{
		{name: "default: DAD runs", dadSkip: false, override: false, want: false},
		{name: "DAD skip enabled", dadSkip: true, override: false, want: true},
		{name: "per-call override skips DAD", dadSkip: false, override: true, want: true},
		{name: "both set", dadSkip: true, override: true, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &network{dadSkip: tc.dadSkip}
			if got := n.shouldSkipDAD(tc.override); got != tc.want {
				t.Fatalf("shouldSkipDAD(%v) with dadSkip=%v = %v, want %v", tc.override, tc.dadSkip, got, tc.want)
			}
		})
	}
}

func TestVIPAddressGaugeRenewalDoesNotDrift(t *testing.T) {
	metrics.VIPAddresses.Reset()
	t.Cleanup(metrics.VIPAddresses.Reset)

	address, err := netlink.ParseAddr("192.0.2.10/32")
	if err != nil {
		t.Fatalf("parsing test address: %v", err)
	}
	n := &network{address: address}
	intf := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}}
	gauge := metrics.VIPAddresses.WithLabelValues("eth0", "IPv4")

	// The first add creates the address; subsequent adds represent DNS renewals.
	n.accountVIPAddressAdd(intf)
	n.accountVIPAddressAdd(intf)
	n.accountVIPAddressAdd(intf)
	if got := testutil.ToFloat64(gauge); got != 1 {
		t.Fatalf("VIP address gauge after renewals is %v, want 1", got)
	}

	n.accountVIPAddressDelete(intf)
	n.accountVIPAddressDelete(intf)
	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics.VIPAddresses)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering VIP address gauge: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("VIP address series remains after repeated deletion: %v", families)
	}
}

func TestVIPAddressGaugeTransfersAcrossDNSChanges(t *testing.T) {
	metrics.VIPAddresses.Reset()
	t.Cleanup(metrics.VIPAddresses.Reset)

	address, err := netlink.ParseAddr("192.0.2.10/32")
	if err != nil {
		t.Fatalf("parsing test address: %v", err)
	}
	n := &network{
		address:         address,
		possibleSubnets: "32",
		dnsName:         "vip.example.com",
	}
	intf := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "dns0"}}
	gauge := metrics.VIPAddresses.WithLabelValues("dns0", "IPv4")

	n.accountVIPAddressAdd(intf)
	if err := n.SetIP("192.0.2.11"); err != nil {
		t.Fatalf("changing DNS VIP: %v", err)
	}
	n.accountVIPAddressAdd(intf)
	if got := testutil.ToFloat64(gauge); got != 1 {
		t.Fatalf("VIP address gauge after transfer is %v, want 1", got)
	}
	if n.trackedVIPAddress != "192.0.2.11/32" {
		t.Fatalf("tracked VIP = %q, want 192.0.2.11/32", n.trackedVIPAddress)
	}

	n.accountVIPAddressDelete(intf)
	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics.VIPAddresses)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering VIP address gauge: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("VIP address series remains after deletion: %v", families)
	}
}

func TestVIPAddressGaugeCountsExistingAddressOnReclaim(t *testing.T) {
	metrics.VIPAddresses.Reset()
	t.Cleanup(metrics.VIPAddresses.Reset)

	address, err := netlink.ParseAddr("198.51.100.20/32")
	if err != nil {
		t.Fatalf("parsing test address: %v", err)
	}
	n := &network{address: address}
	intf := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "reclaim0"}}

	n.accountVIPAddressAdd(intf)
	n.accountVIPAddressAdd(intf)
	if got := testutil.ToFloat64(metrics.VIPAddresses.WithLabelValues("reclaim0", "IPv4")); got != 1 {
		t.Fatalf("reclaimed VIP address gauge = %v, want 1", got)
	}
	n.accountVIPAddressDelete(intf)
}

func TestVIPAddressGaugeSharedVIPReleasesEveryOwner(t *testing.T) {
	metrics.VIPAddresses.Reset()
	t.Cleanup(metrics.VIPAddresses.Reset)

	intf := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "shared0"}}
	owners := make([]*network, 2)
	for i := range owners {
		address, err := netlink.ParseAddr("192.0.2.30/32")
		if err != nil {
			t.Fatalf("parsing test address: %v", err)
		}
		owners[i] = &network{address: address}
		owners[i].accountVIPAddressAdd(intf)
	}
	if got := testutil.ToFloat64(metrics.VIPAddresses.WithLabelValues("shared0", "IPv4")); got != 1 {
		t.Fatalf("shared VIP address gauge = %v, want 1", got)
	}

	// The first owner leaves while the second still advertises the VIP and
	// only releases its metric reference; the second deletes the address.
	owners[0].accountVIPAddressDelete(intf)
	if got := testutil.ToFloat64(metrics.VIPAddresses.WithLabelValues("shared0", "IPv4")); got != 1 {
		t.Fatalf("shared VIP address gauge after first release = %v, want 1", got)
	}
	owners[1].accountVIPAddressDelete(intf)

	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics.VIPAddresses)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering VIP address gauge: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("VIP address series remains after final teardown: %v", families)
	}
}
