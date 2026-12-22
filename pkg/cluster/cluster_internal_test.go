package cluster

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/arp"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/kube-vip/kube-vip/pkg/vip"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/vishvananda/netlink"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

func TestControlPlaneElectionVIPsPreservesConfigOrder(t *testing.T) {
	config := &kubevip.Config{Address: "2001:db8::10,192.0.2.10"}
	want := []string{"2001:db8::10", "192.0.2.10"}
	if got := ControlPlaneElectionVIPs(config); !slices.Equal(got, want) {
		t.Fatalf("ControlPlaneElectionVIPs() = %v, want %v", got, want)
	}
}

type recordingLabeler struct {
	added   chan struct{}
	removed chan struct{}
}

func (l *recordingLabeler) AddLabel(map[string]string) error {
	l.added <- struct{}{}
	return nil
}

func (l *recordingLabeler) RemoveLabel(map[string]string) error {
	l.removed <- struct{}{}
	return nil
}

// stubNetwork is a minimal vip.Network implementation for exercising
// cleanupVIP without a real interface.
type stubNetwork struct {
	ip            string
	deleteIPCalls int
	releaseCalls  int
	trackMetrics  bool
}

func (s *stubNetwork) AddIP(bool, bool, ...int) (bool, error) {
	if s.trackMetrics {
		metrics.TrackVIPAddress("eth0", "IPv4", s.ip+"/32")
	}
	return true, nil
}
func (s *stubNetwork) AddRoute(bool) (bool, error) { return false, nil }
func (s *stubNetwork) ReplaceRoute() error         { return nil }
func (s *stubNetwork) DeleteIP() (bool, error) {
	s.deleteIPCalls++
	if s.trackMetrics {
		metrics.UntrackVIPAddress("eth0", "IPv4", s.ip+"/32")
	}
	return true, nil
}
func (s *stubNetwork) ReleaseAddressMetric() {
	s.releaseCalls++
	if s.trackMetrics {
		metrics.UntrackVIPAddress("eth0", "IPv4", s.ip+"/32")
	}
}
func (s *stubNetwork) DeleteRoute() error            { return nil }
func (s *stubNetwork) UpdateRoutes() (bool, error)   { return false, nil }
func (s *stubNetwork) IsSet() (*netlink.Addr, error) { return nil, nil }
func (s *stubNetwork) IP() string                    { return s.ip }
func (s *stubNetwork) CIDR() string                  { return s.ip + "/32" }
func (s *stubNetwork) IPisLinkLocal() bool           { return false }
func (s *stubNetwork) PrepareRoute() *netlink.Route  { return nil }
func (s *stubNetwork) RouteHash() string             { return "" }
func (s *stubNetwork) SetIP(string) error            { return nil }
func (s *stubNetwork) SetServicePorts(*v1.Service)   {}
func (s *stubNetwork) Interface() string             { return "eth0" }
func (s *stubNetwork) IsDADFAIL() bool               { return false }
func (s *stubNetwork) IsDNS() bool                   { return false }
func (s *stubNetwork) IsDDNS() bool                  { return false }
func (s *stubNetwork) DDNSHostName() string          { return "" }
func (s *stubNetwork) DNSName() string               { return "" }
func (s *stubNetwork) SetMask(string) error          { return nil }
func (s *stubNetwork) SetHasEndpoints(bool)          {}
func (s *stubNetwork) HasEndpoints() bool            { return false }
func (s *stubNetwork) ARPName() string               { return "shared-vip" }
func (s *stubNetwork) GetPossibleSubnets() string    { return "" }
func (s *stubNetwork) DHCPFamily() string            { return "" }
func (s *stubNetwork) IPVSMark() uint32              { return 0 }

// TestCleanupVIPRetainsSharedVIPWithOneSiblingLeft reproduces the off-by-one:
// layer2Update already removes its own ARP claim before cleanupVIP runs, so a
// single remaining sibling must still block deletion.
func TestCleanupVIPRetainsSharedVIPWithOneSiblingLeft(t *testing.T) {
	arpMgr := arp.NewManager(&kubevip.Config{ArpBroadcastRate: 3000})
	netA := &stubNetwork{ip: "192.0.2.10"}
	netB := &stubNetwork{ip: "192.0.2.10"}

	instA := arp.NewInstance(netA, nil)
	instB := arp.NewInstance(netB, nil)
	arpMgr.Insert(instA)
	arpMgr.Insert(instB)

	// Cluster A's layer2Update goroutine ends first and drops its own claim,
	// leaving only sibling B registered.
	arpMgr.Remove(instA)

	c := &Cluster{arpMgr: arpMgr}
	c.cleanupVIP(&kubevip.Config{EnableARP: true}, netA, 0)

	if netA.deleteIPCalls != 0 {
		t.Fatalf("cleanupVIP deleted the shared VIP while a sibling was still registered")
	}
	if netA.releaseCalls != 1 {
		t.Fatalf("cleanupVIP released the VIP address metric %d times, want 1", netA.releaseCalls)
	}
}

// TestCleanupVIPsDeletesControlPlaneVIPHoldingItsOwnARPClaim covers the
// leadership loss path: OnStoppedLeading runs concurrently with the control
// plane layer2Update goroutine, so the VIP's only ARP claim is still the
// caller's own and the address must still be removed before the process exits.
func TestCleanupVIPsDeletesControlPlaneVIPHoldingItsOwnARPClaim(t *testing.T) {
	arpMgr := arp.NewManager(&kubevip.Config{ArpBroadcastRate: 3000})
	network := &stubNetwork{ip: "2001:db8::10"}
	arpMgr.Insert(arp.NewInstance(network, nil))

	c := &Cluster{arpMgr: arpMgr, Network: []vip.Network{network}}
	c.cleanupVIPs(&kubevip.Config{EnableARP: true})

	if network.deleteIPCalls != 1 {
		t.Fatalf("cleanupVIPs made %d DeleteIP calls, want 1", network.deleteIPCalls)
	}
}

func TestControlPlaneFollowsSharedServiceElection(t *testing.T) {
	config := &kubevip.Config{KubernetesLeaderElection: kubevip.KubernetesLeaderElection{LeaseName: "default/shared"}}
	leaseID := lease.NewID(config.LeaderElectionType, "default", "shared")
	leaseMgr := lease.NewManager()
	sharedLease, _ := leaseMgr.Acquire(context.Background(), leaseID, "service", nil)
	serviceParticipation := sharedLease.JoinElection()
	serviceElection := serviceParticipation.Session
	if !serviceParticipation.RunsCampaign() {
		t.Fatal("Service election did not start")
	}
	if !serviceElection.Started() {
		t.Fatal("Service election did not become leader")
	}

	labels := &recordingLabeler{added: make(chan struct{}, 1), removed: make(chan struct{}, 1)}
	cluster := &Cluster{stop: make(chan struct{}), nodeLabelMgr: labels}
	done := make(chan error, 1)
	go func() {
		done <- cluster.StartCluster(context.Background(), config, nil, nil, leaseMgr, func() {})
	}()
	select {
	case <-labels.added:
	case <-time.After(time.Second):
		t.Fatal("control plane did not activate under the shared Service election")
	}

	serviceElection.Stopped()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shared control-plane follower returned an error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("control plane did not stop after shared Service leadership ended")
	}
	select {
	case <-labels.removed:
	default:
		t.Fatal("control-plane label was not removed after shared leadership ended")
	}
	if sharedLease.Ctx.Err() != nil || leaseMgr.Get(leaseID) != sharedLease {
		t.Fatal("control-plane cleanup cancelled the surviving Service lease")
	}
	leaseMgr.Delete(leaseID, "service", sharedLease)
}

func TestStopAndWaitPreservingUpgradesInProgressStop(t *testing.T) {
	done := make(chan struct{})
	service := &Cluster{
		stop: make(chan struct{}),
		service: &servicesWorker{
			stop:     make(chan struct{}),
			done:     done,
			stopping: true,
		},
	}

	returned := make(chan struct{})
	go func() {
		service.StopAndWaitPreserving("192.0.2.10")
		close(returned)
	}()

	deadline := time.Now().Add(time.Second)
	for {
		service.stopMu.Lock()
		_, preserving := service.service.preserveVIPs["192.0.2.10"]
		service.stopMu.Unlock()
		if preserving {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("preserving stop did not update the in-progress worker shutdown")
		}
		time.Sleep(time.Millisecond)
	}

	service.finishServicesWorker(done)
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("preserving stop did not return after worker cleanup completed")
	}
}

func TestGenerateLabelsFromConfig(t *testing.T) {
	tests := []struct {
		name    string
		address string
		want    string
	}{
		{name: "ipv4", address: "192.0.2.20", want: "192.0.2.20"},
		{name: "ipv6", address: "2001:db8::20", want: "20010db8000000000000000000000020"},
		{name: "dual-stack", address: "192.0.2.20,2001:db8::20", want: "192.0.2.20_20010db8000000000000000000000020"},
		{name: "dual-stack with spaces", address: "192.0.2.20, 2001:db8::20", want: "192.0.2.20_20010db8000000000000000000000020"},
		{name: "dual-stack ipv6 first", address: "2001:db8::20,192.0.2.20", want: "20010db8000000000000000000000020_192.0.2.20"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels := generateLabelsFromConfig(tt.address, kubevip.HasIP)
			got, ok := labels[kubevip.HasIP]
			if !ok || len(labels) != 1 {
				t.Fatalf("expected a single label %q, got %v", kubevip.HasIP, labels)
			}
			if got != tt.want {
				t.Errorf("label value = %q, want %q", got, tt.want)
			}
			if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
				t.Errorf("label value %q is not a valid label value: %v", got, errs)
			}
		})
	}
}

// TestCleanupServiceVIPsPreservingReleasesAddressMetric covers a Service
// stopping while a sibling keeps the shared VIP: the kernel address stays on
// the interface, so only this owner's VIP address metric reference is released.
func TestCleanupServiceVIPsPreservingReleasesAddressMetric(t *testing.T) {
	metrics.VIPAddresses.Reset()
	t.Cleanup(metrics.VIPAddresses.Reset)

	const shared = "192.0.2.77"
	network := &stubNetwork{ip: shared, trackMetrics: true}
	if _, err := network.AddIP(false, false); err != nil {
		t.Fatal(err)
	}
	sibling := &stubNetwork{ip: shared, trackMetrics: true}
	if _, err := sibling.AddIP(false, false); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.VIPAddresses.WithLabelValues("eth0", "IPv4")); got != 1 {
		t.Fatalf("shared VIP address gauge = %v, want 1", got)
	}

	done := make(chan struct{})
	cluster := &Cluster{
		Network: []vip.Network{network},
		service: &servicesWorker{done: done, preserveVIPs: map[string]struct{}{shared: {}}},
	}
	cluster.cleanupServiceVIPs(&kubevip.Config{}, done)

	if network.releaseCalls != 1 || network.deleteIPCalls != 0 {
		t.Fatalf("preserving teardown: releases=%d deletes=%d, want 1/0", network.releaseCalls, network.deleteIPCalls)
	}
	if got := testutil.ToFloat64(metrics.VIPAddresses.WithLabelValues("eth0", "IPv4")); got != 1 {
		t.Fatalf("VIP address gauge after preserving teardown = %v, want 1", got)
	}

	// The remaining owner removes the kernel address and its own reference.
	if _, err := sibling.DeleteIP(); err != nil {
		t.Fatal(err)
	}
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
