package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/cluster"
	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/instance"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/services"
	"github.com/kube-vip/kube-vip/pkg/vip"
	"github.com/vishvananda/netlink"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	retainTestNamespace = "kube-system"
	retainTestLease     = "plndr-svcs-lock"
	retainTestLeaseName = retainTestNamespace + "/" + retainTestLease
	retainTestL         = 6 * time.Second // LeaseDuration
	retainTestVIP       = "192.0.2.10"
)

// A planned upgrade replaces the kube-vip Pod on the holder node. The new Pod
// has the same identity (NodeName) and must renew the existing Lease in place:
// same holder, no leader transition, and faster than one LeaseDuration.
// The "other-identity" case is a sanity check that the harness does observe a
// holder change when the identity differs, and only after the Lease expires.
func TestGlobalSameIdentityReacquireKeepsHolder(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		sameHolder bool
	}{
		{name: "same-identity", next: "node-a", sameHolder: true},
		{name: "other-identity-sanity", next: "node-b", sameHolder: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newRetainTestAPI(t)
			manager := &election.Manager{KubernetesClient: api.client}

			first := startGlobalMember(t, api.client, manager, retainTestConfig("node-a", retainTestL), true)
			first.waitStarted(t, retainTestL)
			before := getRetainLease(t, api.client)
			if holder(before) != "node-a" {
				t.Fatalf("first holder = %q, want node-a", holder(before))
			}
			first.stop(t)
			stopped := time.Now()
			after := getRetainLease(t, api.client)
			t.Logf("after cancel: holder=%q transitions=%d leaseDurationSeconds=%d",
				holder(after), transitions(after), leaseSeconds(after))

			second := startGlobalMember(t, api.client, manager, retainTestConfig(tc.next, retainTestL), true)
			second.waitStarted(t, 3*retainTestL)
			restart := time.Since(stopped)
			got := getRetainLease(t, api.client)
			second.stop(t)
			t.Logf("after restart: holder=%q transitions=%d (before %d) restart=%s",
				holder(got), transitions(got), transitions(before), restart)

			if holder(got) != tc.next {
				t.Fatalf("holder after restart = %q, want %q", holder(got), tc.next)
			}
			if holder(after) != "node-a" {
				t.Errorf("holder between Pods = %q, want node-a (Lease must not be released)", holder(after))
			}
			if !tc.sameHolder {
				if transitions(got) != transitions(before)+1 {
					t.Errorf("sanity: leaderTransitions = %d, want %d for a different identity", transitions(got), transitions(before)+1)
				}
				if restart < retainTestL-time.Second {
					t.Errorf("sanity: other identity acquired after %s, want no takeover before Lease expiry %s", restart, retainTestL)
				}
				return
			}
			if transitions(got) != transitions(before) {
				t.Errorf("leaderTransitions = %d, want unchanged %d for the same identity", transitions(got), transitions(before))
			}
			if restart >= retainTestL {
				t.Errorf("restart took %s, want < LeaseDuration %s", restart, retainTestL)
			}
		})
	}
}

// Real lifecycle: Common.GlobalLeader -> Common.OnStartedLeading (services
// watcher) -> cancel -> Common.OnStoppedLeading -> Processor.Stop ->
// Cluster.StopAndWait -> cleanupServiceVIPs -> vip.Network.DeleteIP. Only the
// network boundary (vip.Network) and the API server storage are fakes.
func TestGlobalCancelRetainsLeaseAndCleansVIP(t *testing.T) {
	api := newRetainTestAPI(t)
	m := startRealMember(t, api, retainTestConfig("node-a", retainTestL), func(c *Common, ctx context.Context) {
		c.GlobalLeader(ctx, retainTestLeaseName, true) // as arp.go/bgp.go/table.go
	})
	waitHolder(t, api.client, "node-a", retainTestL)
	if !m.net.isPresent() {
		t.Fatal("VIP was not added before cancellation")
	}
	m.stop(t)

	deleted, holderAtDelete := m.net.deleted()
	if !deleted || m.net.isPresent() {
		t.Fatal("DeleteIP did not complete before the global election runner returned")
	}
	if holderAtDelete != "node-a" {
		t.Errorf("holder at DeleteIP = %q, want node-a (VIP removed before Lease handover)", holderAtDelete)
	}
	if got := holder(getRetainLease(t, api.client)); got != "node-a" {
		t.Errorf("holder after cancel = %q, want node-a (Lease retained)", got)
	}
}

// stopOnlyActions keeps Common.OnStoppedLeading but replaces OnStartedLeading
// with a member that starts no services watcher. ServicesWatcher also calls
// Processor.Stop on exit (watch_services.go:194); without it, the only cleanup
// path left is Common.OnStoppedLeading -> svcProcessor.Stop.
type stopOnlyActions struct{ *Common }

func (stopOnlyActions) OnStartedLeading(ctx context.Context) { <-ctx.Done() }

// Common.OnStoppedLeading itself must remove the VIP before killFunc and before
// the runner returns, while the Lease is still held. Deterministic: no watcher
// races with this path.
func TestGlobalOnStoppedLeadingCleansVIPWithoutWatcher(t *testing.T) {
	api := newRetainTestAPI(t)
	m := startRealMember(t, api, retainTestConfig("node-a", retainTestL), func(c *Common, ctx context.Context) {
		// Same arguments as Common.GlobalLeader for ARP/BGP/routing table.
		c.runGlobalElectionWithVIPProvider(ctx, stopOnlyActions{c}, retainTestLeaseName, c.config, c.electionMgr,
			c.svcProcessor.OwnedServiceVIPs, true)
	})
	waitHolder(t, api.client, "node-a", retainTestL)
	m.stop(t)

	if m.kills.Load() == 0 {
		t.Fatal("Common.OnStoppedLeading did not run before the runner returned")
	}
	if got := m.vipAtKill.Load(); got != 2 {
		t.Errorf("VIP present at killFunc = %v, want removed by Common.OnStoppedLeading -> svcProcessor.Stop", got == 1)
	}
	deleted, holderAtDelete := m.net.deleted()
	if !deleted || m.net.isPresent() {
		t.Fatal("DeleteIP did not complete before the runner returned")
	}
	if holderAtDelete != "node-a" {
		t.Errorf("holder at DeleteIP = %q, want node-a", holderAtDelete)
	}
	if got := holder(getRetainLease(t, api.client)); got != "node-a" {
		t.Errorf("holder after cancel = %q, want node-a (Lease retained)", got)
	}
}

// Renew failure without cancellation also keeps the Lease (intentional: a
// client-go release happens before OnStoppedLeading, i.e. before VIP cleanup).
// The member stops leading and removes its VIP; a peer takes over only after
// the Lease expires.
func TestGlobalRenewFailureRetainsLeaseUntilExpiry(t *testing.T) {
	const l = 10 * time.Second // well above RenewDeadline+RetryPeriod, so release vs expiry is distinguishable
	api := newRetainTestAPI(t)
	manager := &election.Manager{KubernetesClient: api.client}
	a := startRealMember(t, api, retainTestConfig("node-a", l), func(c *Common, ctx context.Context) {
		c.GlobalLeader(ctx, retainTestLeaseName, true)
	})
	waitHolder(t, api.client, "node-a", l)
	peer := startGlobalMember(t, api.client, manager, retainTestConfig("node-b", l), true)
	time.Sleep(1500 * time.Millisecond) // let the peer observe the valid Lease

	failed := time.Now()
	api.failRenewOf.Store("node-a") // node-a renewals fail; the parent context stays live
	select {
	case <-a.done:
	case <-time.After(3 * l):
		t.Fatal("node-a did not stop after renew failure")
	}
	deleted, holderAtDelete := a.net.deleted()
	if !deleted || a.net.isPresent() {
		t.Fatal("VIP was not removed after renew failure")
	}
	if holderAtDelete != "node-a" {
		t.Errorf("holder at DeleteIP = %q, want node-a (Lease not cleared before cleanup)", holderAtDelete)
	}
	if a.kills.Load() == 0 {
		t.Error("Common.OnStoppedLeading (killFunc) was not called after renew failure")
	}
	if got := holder(getRetainLease(t, api.client)); got != "node-a" {
		t.Errorf("holder after renew failure = %q, want node-a (Lease retained)", got)
	}

	peer.waitStarted(t, 3*l)
	takeover := time.Since(failed)
	t.Logf("renew failure -> peer takeover after %s (L=%s)", takeover, l)
	if takeover < l-2*time.Second {
		t.Errorf("peer took over after %s, want only after Lease expiry (~%s)", takeover, l)
	}
	peer.stop(t)
}

// WireGuard global services (svc_election=false) keeps upstream release on
// cancellation. Runs through the real WireGuard.StartServices entrypoint.
func TestWireGuardGlobalServicesReleasesLeaseOnCancel(t *testing.T) {
	api := newRetainTestAPI(t)
	config := retainTestConfig("node-a", retainTestL)
	config.ServicesLeaseName = retainTestLeaseName
	m := startRealMember(t, api, config, func(c *Common, ctx context.Context) {
		w := &WireGuard{Common: *c}
		if err := w.StartServices(ctx); err != nil {
			t.Error(err)
		}
	})
	waitHolder(t, api.client, "node-a", retainTestL)
	m.stop(t)
	if got := holder(getRetainLease(t, api.client)); got != "" {
		t.Errorf("holder after cancel = %q, want released (empty) for WireGuard", got)
	}
}

// The static-VIP global election (WireGuard control plane) keeps upstream release.
func TestGlobalStaticVIPElectionReleasesLeaseOnCancel(t *testing.T) {
	api := newRetainTestAPI(t)
	config := retainTestConfig("node-a", retainTestL)
	m := &retainMember{actions: &retainActions{started: make(chan struct{}), client: api.client}, done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	t.Cleanup(cancel)
	common := &Common{config: config, leaseMgr: lease.NewManager(), killFunc: func() {}}
	go func() {
		defer close(m.done)
		common.runGlobalElection(ctx, m.actions, retainTestLeaseName, config, &election.Manager{KubernetesClient: api.client}, []string{retainTestVIP})
	}()
	m.waitStarted(t, retainTestL)
	m.stop(t)
	if got := holder(getRetainLease(t, api.client)); got != "" {
		t.Errorf("holder after cancel = %q, want released (empty)", got)
	}
}

func retainTestConfig(node string, l time.Duration) *kubevip.Config {
	config := &kubevip.Config{NodeName: node, LeaderElectionType: "kubernetes", DebounceTime: "0s"}
	config.LeaseDuration, config.RenewDeadline, config.RetryPeriod = int(l/time.Second), 4, 1
	return config
}

// --- election-only member with fake Actions (used for identity checks) ---

type retainMember struct {
	actions *retainActions
	cancel  context.CancelFunc
	done    chan struct{}
}

func startGlobalMember(t *testing.T, client *kubernetes.Clientset, manager *election.Manager, config *kubevip.Config, retain bool) *retainMember {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m := &retainMember{
		actions: &retainActions{started: make(chan struct{}), client: client},
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	// A fresh lease.Manager per member models a new process (Pod).
	common := &Common{config: config, leaseMgr: lease.NewManager(), killFunc: func() {}}
	go func() {
		defer close(m.done)
		common.runGlobalElectionWithVIPProvider(ctx, m.actions, retainTestLeaseName, config, manager,
			lease.StaticVIPProvider([]string{retainTestVIP}), retain)
	}()
	t.Cleanup(cancel)
	return m
}

func (m *retainMember) waitStarted(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-m.actions.started:
	case <-time.After(timeout):
		t.Fatalf("member did not start leading within %s", timeout)
	}
}

func (m *retainMember) stop(t *testing.T) {
	t.Helper()
	m.cancel()
	select {
	case <-m.done:
	case <-time.After(2 * retainTestL):
		t.Fatal("global election runner did not return after cancellation")
	}
}

type retainActions struct {
	started chan struct{}
	client  *kubernetes.Clientset
}

func (a *retainActions) OnStartedLeading(ctx context.Context) {
	close(a.started)
	<-ctx.Done()
}
func (*retainActions) OnStoppedLeading()  {}
func (*retainActions) OnNewLeader(string) {}

// --- real Common + services.Processor member with a fake vip.Network ---

type realMember struct {
	net   *retainNetwork
	kills atomic.Int32
	// vipAtKill records whether the VIP was still present when Common's
	// OnStoppedLeading reached killFunc (1 = present, 2 = removed).
	vipAtKill atomic.Int32
	cancel    context.CancelFunc
	done      chan struct{}
}

func startRealMember(t *testing.T, api *retainTestAPI, config *kubevip.Config, run func(*Common, context.Context)) *realMember {
	t.Helper()
	m := &realMember{net: &retainNetwork{ip: retainTestVIP, client: api.client}, done: make(chan struct{})}
	leaseMgr := lease.NewManager()
	electionMgr := &election.Manager{KubernetesClient: api.client}
	// clientSet nil skips address recovery; rwClientSet serves the Services watch.
	processor, err := services.NewServicesProcessor(config, nil, nil, api.client, nil, nil, nil, electionMgr, leaseMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	serviceCluster, err := cluster.InitCluster(config, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	serviceCluster.Network = []vip.Network{m.net}
	var workers sync.WaitGroup
	if err := serviceCluster.StartLoadBalancerService(context.Background(), config, nil, "svc", &workers); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { serviceCluster.StopAndWait(); workers.Wait() }) // idempotent; unblocks a failed test
	processor.ServiceInstances = []*instance.Instance{{ServiceUID: "svc-uid", Clusters: []*cluster.Cluster{serviceCluster}}}

	common := &Common{
		config: config, closing: &atomic.Bool{}, killFunc: func() {
			m.kills.Add(1)
			if m.net.isPresent() {
				m.vipAtKill.CompareAndSwap(0, 1)
			} else {
				m.vipAtKill.CompareAndSwap(0, 2)
			}
		},
		svcProcessor: processor, mutex: &sync.Mutex{}, electionMgr: electionMgr, leaseMgr: leaseMgr,
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		defer close(m.done)
		run(common, ctx)
	}()
	return m
}

func (m *realMember) stop(t *testing.T) {
	t.Helper()
	m.cancel()
	select {
	case <-m.done:
	case <-time.After(2 * retainTestL):
		t.Fatal("runner did not return after cancellation")
	}
}

// retainNetwork is the network boundary fake: DeleteIP records the Lease
// holder seen at the moment the address is removed.
type retainNetwork struct {
	ip     string
	client *kubernetes.Clientset

	mu             sync.Mutex
	present        bool
	deleteCalled   bool
	holderAtDelete string
}

func (n *retainNetwork) AddIP(bool, bool, ...int) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.present = true
	return true, nil
}

func (n *retainNetwork) DeleteIP() (bool, error) {
	l, err := n.client.CoordinationV1().Leases(retainTestNamespace).Get(context.Background(), retainTestLease, metav1.GetOptions{})
	n.mu.Lock()
	defer n.mu.Unlock()
	n.deleteCalled = true
	if err == nil {
		n.holderAtDelete = holder(l)
	}
	deleted := n.present
	n.present = false
	return deleted, nil
}

func (n *retainNetwork) isPresent() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.present
}

func (n *retainNetwork) deleted() (bool, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.deleteCalled, n.holderAtDelete
}

func (*retainNetwork) AddRoute(bool) (bool, error)   { return false, nil }
func (*retainNetwork) ReplaceRoute() error           { return nil }
func (*retainNetwork) DeleteRoute() error            { return nil }
func (*retainNetwork) UpdateRoutes() (bool, error)   { return false, nil }
func (*retainNetwork) IsSet() (*netlink.Addr, error) { return nil, nil }
func (n *retainNetwork) IP() string                  { return n.ip }
func (n *retainNetwork) CIDR() string                { return n.ip + "/32" }
func (*retainNetwork) IPisLinkLocal() bool           { return false }
func (*retainNetwork) PrepareRoute() *netlink.Route  { return nil }
func (*retainNetwork) RouteHash() string             { return "" }
func (*retainNetwork) SetIP(string) error            { return nil }
func (*retainNetwork) SetServicePorts(*v1.Service)   {}
func (*retainNetwork) Interface() string             { return "eth0" }
func (*retainNetwork) IsDADFAIL() bool               { return false }
func (*retainNetwork) IsDNS() bool                   { return false }
func (*retainNetwork) IsDDNS() bool                  { return false }
func (*retainNetwork) DDNSHostName() string          { return "" }
func (*retainNetwork) DNSName() string               { return "" }
func (*retainNetwork) SetMask(string) error          { return nil }
func (*retainNetwork) SetHasEndpoints(bool)          {}
func (*retainNetwork) HasEndpoints() bool            { return false }
func (*retainNetwork) ARPName() string               { return "" }
func (*retainNetwork) GetPossibleSubnets() string    { return "" }
func (*retainNetwork) DHCPFamily() string            { return "" }
func (*retainNetwork) IPVSMark() uint32              { return 0 }

// --- Lease helpers and fake API ---

func waitHolder(t *testing.T, client *kubernetes.Clientset, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		l, err := client.CoordinationV1().Leases(retainTestNamespace).Get(context.Background(), retainTestLease, metav1.GetOptions{})
		if err == nil && holder(l) == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Lease holder did not become %q within %s", want, timeout)
}

func getRetainLease(t *testing.T, client *kubernetes.Clientset) *coordinationv1.Lease {
	t.Helper()
	l, err := client.CoordinationV1().Leases(retainTestNamespace).Get(context.Background(), retainTestLease, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func holder(l *coordinationv1.Lease) string {
	if l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

func transitions(l *coordinationv1.Lease) int32 {
	if l.Spec.LeaseTransitions == nil {
		return 0
	}
	return *l.Spec.LeaseTransitions
}

func leaseSeconds(l *coordinationv1.Lease) int32 {
	if l.Spec.LeaseDurationSeconds == nil {
		return 0
	}
	return *l.Spec.LeaseDurationSeconds
}

// retainTestAPI keeps the real client-go election and transport; only the
// test server supplies Lease storage. Service watches stay open and empty.
// failRenewOf makes Lease writes holding that identity fail with 500.
type retainTestAPI struct {
	client      *kubernetes.Clientset
	failRenewOf atomic.Value // string
}

func newRetainTestAPI(t *testing.T) *retainTestAPI {
	t.Helper()
	api := &retainTestAPI{}
	api.failRenewOf.Store("")
	var mu sync.Mutex
	var stored *coordinationv1.Lease
	closing := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(r.URL.Path, "/leases") {
			if r.URL.Query().Get("watch") == "true" {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-closing:
				}
				return
			}
			_ = json.NewEncoder(w).Encode(v1.ServiceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}})
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			if stored == nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Reason: metav1.StatusReasonNotFound, Code: 404})
				return
			}
		case http.MethodPost, http.MethodPut:
			var updated coordinationv1.Lease
			if err := json.NewDecoder(r.Body).Decode(&updated); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if fail := api.failRenewOf.Load().(string); fail != "" && holder(&updated) == fail {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Reason: metav1.StatusReasonInternalError, Code: 500})
				return
			}
			updated.TypeMeta = metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"}
			updated.ResourceVersion = "1"
			stored = &updated
		default:
			t.Errorf("unexpected election request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode(stored)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(closing) }) // runs first: unblock open watches
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json", AcceptContentTypes: "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	api.client = client
	return api
}
