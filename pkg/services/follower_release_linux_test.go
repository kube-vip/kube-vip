//go:build linux

package services

import (
	"runtime"
	"slices"
	"testing"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A follower may share the host with the control-plane VIP or another kube-vip
// instance, so it must remove only the VIPs of its own Services.
func TestReleaseFollowerAddressesLeavesForeignVIPs(t *testing.T) {
	const serviceVIP, otherVIP = "192.0.2.10/32", "192.0.2.99/32"
	for _, test := range []struct {
		name   string
		holder string
		vip    string // control-plane VIP of this process
		other  string // VIP this node holds under another instance's Lease
		want   []string
	}{
		{name: "peer holds the Lease", holder: "node-b", want: []string{otherVIP}},
		{name: "this node holds the Lease", holder: "node-a", want: []string{serviceVIP, otherVIP}},
		{name: "address is the control-plane VIP", holder: "node-b", vip: "192.0.2.10", want: []string{serviceVIP, otherVIP}},
		{name: "another instance holds the address here", holder: "node-b", other: "192.0.2.10", want: []string{serviceVIP, otherVIP}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			original, err := netns.Get()
			if err != nil {
				t.Fatal(err)
			}
			defer original.Close()
			isolated, err := netns.New()
			if err != nil {
				if requireNetworkNamespaces {
					t.Fatalf("creating isolated network namespace: %v", err)
				}
				t.Skipf("creating isolated network namespace: %v", err)
			}
			defer isolated.Close()
			defer func() {
				if err := netns.Set(original); err != nil {
					t.Errorf("restoring network namespace: %v", err)
				}
			}()
			loopback, err := netlink.LinkByName("lo")
			if err != nil {
				t.Fatal(err)
			}
			if err := netlink.LinkSetUp(loopback); err != nil {
				t.Fatal(err)
			}
			link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "kvfollow0"}}
			if err := netlink.LinkAdd(link); err != nil {
				t.Fatal(err)
			}
			for _, value := range []string{serviceVIP, otherVIP} {
				address, err := netlink.ParseAddr(value)
				if err != nil {
					t.Fatal(err)
				}
				address.Protocol = recoveryProtocol
				if err := netlink.AddrReplace(link, address); err != nil {
					t.Fatal(err)
				}
			}

			var leases []coordinationv1.Lease
			if test.other != "" {
				annotations, err := kubevip.WithLeaseVIPs(nil, "other", recoveryProtocol, []string{test.other})
				if err != nil {
					t.Fatal(err)
				}
				self := "node-a"
				leases = append(leases, coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default", Annotations: annotations},
					Spec:       coordinationv1.LeaseSpec{HolderIdentity: &self},
				})
			}
			processor := &Processor{
				serviceLock: newTestServiceLocks(),
				config: &kubevip.Config{
					EnableARP:          true,
					EnableControlPlane: test.vip != "",
					VIP:                test.vip,
					LeaderElectionType: "kubernetes",
					NodeName:           "node-a",
					RoutingProtocol:    recoveryProtocol,
					ServiceNamespace:   "default",
					ServicesLeaseName:  "default/kubevip-service",
				},
				clientSet:     recoveryTestClientWithLeases(t, test.holder, leases),
				lbClassFilter: lbClassFilter,
			}
			initializeTestElectionCoordinators(processor)
			if err := processor.ReleaseFollowerAddresses(t.Context()); err != nil {
				t.Fatal(err)
			}
			addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, address := range addresses {
				got = append(got, address.IPNet.String())
			}
			slices.Sort(got)
			if !slices.Equal(got, test.want) {
				t.Fatalf("addresses = %v, want %v", got, test.want)
			}
		})
	}
}
