//go:build linux && integration

package cluster

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/kube-vip/kube-vip/pkg/arp"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/networkinterface"
	"github.com/kube-vip/kube-vip/pkg/vip"
	"github.com/vishvananda/netlink"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Run inside a fresh network namespace. The peer kernel answers ARP on a veth.
func TestServiceIPv4ConflictBeforeAdd(t *testing.T) {
	t.Setenv("svc_arpConflictDetection", "true")
	link := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "vip-test"}, PeerName: "peer-test"}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	peer, err := netlink.LinkByName(link.PeerName)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []netlink.Link{link, peer} {
		if err := netlink.LinkSetUp(l); err != nil {
			t.Fatal(err)
		}
	}
	addr, err := netlink.ParseAddr("198.18.1.42/32")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(peer, addr); err != nil {
		t.Fatal(err)
	}
	cfg := &kubevip.Config{EnableARP: true, Interface: link.Name, VIP: addr.IP.String(), VIPSubnet: "32"}
	if err := kubevip.ParseEnvironment(cfg); err != nil {
		t.Fatal(err)
	}
	manager := arp.NewManager(cfg)
	c, err := InitCluster(cfg, false, networkinterface.NewManager(), manager, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := c.Network[0]
	n.SetServicePorts(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}})
	var workers sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); workers.Wait() }()
	if err := c.StartLoadBalancerService(ctx, cfg, nil, "test", &workers); !errors.Is(err, vip.ErrServiceIPv4Probe) {
		t.Fatalf("expected a retryable VIP probe failure, got %v", err)
	}
	if got := manager.Count(n.ARPName()); got != 0 {
		t.Fatalf("advertiser count after conflict = %d", got)
	}
	for _, precheck := range []bool{false, true} {
		if added, err := n.AddIP(precheck, false); err == nil || added {
			t.Fatalf("foreign owner accepted: added=%v err=%v", added, err)
		}
		if a, err := n.IsSet(); err != nil || a != nil {
			t.Fatalf("VIP installed despite conflict: %v %v", a, err)
		}
	}
	if err := netlink.AddrDel(peer, addr); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetDown(link); err != nil {
		t.Fatal(err)
	}
	if added, err := n.AddIP(true, false); added || err == nil {
		t.Fatalf("inconclusive probe accepted: %v %v", added, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	if added, err := n.AddIP(true, false); !added || err != nil {
		t.Fatalf("free VIP after retry: %v %v", added, err)
	}
	if a, err := n.IsSet(); err != nil || a == nil || !a.IP.Equal(net.ParseIP("198.18.1.42")) {
		t.Fatalf("missing VIP: %v %v", a, err)
	}
}
