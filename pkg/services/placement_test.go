package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestPlacerAssign(t *testing.T) {
	keys := placementKeys(6)
	for _, tt := range []struct {
		name    string
		members []placementMember
		want    map[string]string
	}{
		{
			name: "least loaded candidate",
			members: []placementMember{
				{node: "a", campaigning: []string{"default/own-1", "default/own-2", "default/new"}, leading: []string{"default/own-1", "default/own-2"}},
				{node: "b", campaigning: []string{"default/new"}},
				{node: "c", campaigning: []string{"default/own-3", "default/new"}, leading: []string{"default/own-3"}},
			},
			want: map[string]string{"default/new": "b"},
		},
		{
			name:    "a batch is spread, ties go to the lower node name",
			members: []placementMember{{node: "b", campaigning: keys}, {node: "c", campaigning: keys}, {node: "a", campaigning: keys}},
			want:    map[string]string{keys[0]: "a", keys[1]: "b", keys[2]: "c", keys[3]: "a", keys[4]: "b", keys[5]: "c"},
		},
		{
			// b leads nothing but has no local endpoint, say.
			name: "only candidates",
			members: []placementMember{
				{node: "a", campaigning: []string{"default/own-1", "default/local"}, leading: []string{"default/own-1"}},
				{node: "b"},
			},
			want: map[string]string{"default/local": "a"},
		},
		{
			name:    "led Leases are left alone",
			members: []placementMember{{node: "a", campaigning: keys, leading: keys}, {node: "b", campaigning: keys}},
			want:    map[string]string{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// No settle time: every candidacy counts at once.
			if got := newPlacer(0, time.Minute).assign(time.Now(), tt.members); !maps.Equal(got, tt.want) {
				t.Fatalf("targets = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlacerWaitsForCandidaciesToSettle(t *testing.T) {
	p := newPlacer(time.Second, time.Minute)
	now := time.Now()
	key := "default/kubevip-svc"
	// b, which leads less, announces its candidacy a moment after a.
	a := placementMember{node: "a", campaigning: []string{key, "default/kubevip-1"}, leading: []string{"default/kubevip-1"}}
	if got := p.assign(now, []placementMember{a}); len(got) != 0 {
		t.Fatalf("assigned %v before the candidacy settled", got)
	}
	b := placementMember{node: "b", campaigning: []string{key}}
	if got := p.assign(now.Add(time.Second), []placementMember{a, b})[key]; got != "b" {
		t.Fatalf("target = %q, want b", got)
	}
}

// What the placer handed out counts at once: its next decisions must not wait for the targets
// to report that they lead.
func TestPlacerCountsWhatItHandedOut(t *testing.T) {
	p := newPlacer(0, time.Minute)
	now := time.Now()
	nodes := []string{"a", "b", "c"}
	var keys []string
	count := map[string]int{}
	for i := range 9 {
		keys = append(keys, fmt.Sprintf("default/kubevip-svc-%d", i))
		var members []placementMember
		for _, node := range nodes {
			members = append(members, placementMember{node: node, campaigning: keys}) // nobody reports leading yet
		}
		target := p.assign(now, members)[keys[i]]
		count[target]++
		lowest, highest := 9, 0
		for _, node := range nodes {
			lowest, highest = min(lowest, count[node]), max(highest, count[node])
		}
		if highest-lowest > 1 {
			t.Fatalf("after %d Leases the targets are %v", i+1, count)
		}
	}
}

func TestPlacerDropsAnAssignmentOnceLedOrWithdrawn(t *testing.T) {
	p := newPlacer(0, time.Minute)
	now := time.Now()
	key := "default/kubevip-svc"
	a := placementMember{node: "a", campaigning: []string{key}}
	b := placementMember{node: "b", campaigning: []string{key}}
	if got := p.assign(now, []placementMember{a, b})[key]; got != "a" {
		t.Fatalf("target = %q, want a", got)
	}
	// a withdraws (its endpoint went away): b gets it.
	if got := p.assign(now, []placementMember{{node: "a"}, b})[key]; got != "b" {
		t.Fatalf("target after a withdrew = %q, want b", got)
	}
	b.leading = []string{key}
	if got := p.assign(now, []placementMember{{node: "a"}, b}); len(got) != 0 {
		t.Fatalf("targets once the Lease is led = %v, want none", got)
	}
}

// A Lease held by an instance that is not a member looks free but cannot be taken. It must not
// weigh on its target for ever, and once its holder is gone it must not wait for a target.
func TestPlacementConfigMemberLeaseName(t *testing.T) {
	for _, tt := range []struct{ instance, want string }{
		{"", "kubevip-member-node-1"},
		{"edge", "kubevip-member-edge-node-1"},
		{"Edge_LB", "kubevip-member-edge-lb-node-1"},
	} {
		if got := placementConfigFor(&kubevip.Config{NodeName: "node-1", InstanceName: tt.instance}).member; got != tt.want {
			t.Errorf("member Lease for instance %q = %q, want %q", tt.instance, got, tt.want)
		}
	}
}

func TestPlacerParksALeaseItsTargetDoesNotTake(t *testing.T) {
	p := newPlacer(0, 10*time.Second)
	now := time.Now()
	stuck, next := "default/kubevip-a-stuck", "default/kubevip-b-next"
	a := placementMember{node: "a", campaigning: []string{stuck}}
	b := placementMember{node: "b", campaigning: []string{stuck}}
	if got := p.assign(now, []placementMember{a, b})[stuck]; got != "a" {
		t.Fatalf("target = %q, want a", got)
	}
	a.campaigning, b.campaigning = []string{stuck, next}, []string{stuck, next}
	got := p.assign(now.Add(10*time.Second), []placementMember{a, b})
	if got[stuck] != placementAnyCandidate {
		t.Fatalf("target after the timeout = %q, want it open to any candidate", got[stuck])
	}
	if got[next] != "a" {
		t.Fatalf("target of the next Lease = %q, want a: the stuck Lease must no longer count", got[next])
	}
}

const placementTestLease = 2 * time.Second

// placementCluster runs one view per node against a shared fake API server and stands in for
// the Service Leases: take hands a Lease to the first node that asks.
type placementCluster struct {
	t      *testing.T
	client *fake.Clientset
	views  map[string]*placementView

	mu        sync.Mutex
	holders   map[string]string
	campaigns map[string]*placementCampaign // node + " " + key
}

// join starts a campaign for key on node and remembers it for lead.
func (c *placementCluster) join(node, key string) *placementCampaign {
	campaign := c.views[node].campaign(key)
	c.mu.Lock()
	c.campaigns[node+" "+key] = campaign
	c.mu.Unlock()
	return campaign
}

func (c *placementCluster) joinAll(keys ...string) {
	for node := range c.views {
		for _, key := range keys {
			c.join(node, key)
		}
	}
}

// lead reports that node's campaign for key leads.
func (c *placementCluster) lead(node, key string) {
	c.mu.Lock()
	campaign := c.campaigns[node+" "+key]
	c.mu.Unlock()
	campaign.setLeading(true)
}

func newPlacementCluster(t *testing.T, nodes ...string) *placementCluster {
	c := &placementCluster{t: t, client: fake.NewClientset(), views: map[string]*placementView{}, holders: map[string]string{},
		campaigns: map[string]*placementCampaign{}}
	for _, node := range nodes {
		c.start(node)
	}
	t.Cleanup(func() {
		for _, v := range c.views {
			v.stop()
		}
	})
	return c
}

func (c *placementCluster) start(node string) *placementView {
	v := newPlacementView(c.client, placementConfig{node: node, member: placementMemberPrefix + node, namespace: "kube-system",
		leaseDuration: placementTestLease, settle: 100 * time.Millisecond})
	c.views[node] = v
	return v
}

func (c *placementCluster) eventually(what string, cond func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			c.t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// step lets every node take the free Leases it is allowed to, as its electors would.
func (c *placementCluster) step(keys []string) {
	for node, v := range c.views {
		for _, key := range keys {
			c.mu.Lock()
			_, held := c.holders[key]
			c.mu.Unlock()
			if held || !v.allow(key) {
				continue
			}
			c.mu.Lock()
			_, held = c.holders[key]
			if !held {
				c.holders[key] = node
			}
			c.mu.Unlock()
			if !held {
				c.lead(node, key)
			}
		}
	}
}

func (c *placementCluster) settle(keys []string) map[string]int {
	c.t.Helper()
	c.eventually("every Lease is held", func() bool {
		c.step(keys)
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, key := range keys {
			if _, held := c.holders[key]; !held {
				return false
			}
		}
		return true
	})
	count := map[string]int{}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, node := range c.holders {
		count[node]++
	}
	return count
}

func placementKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("default/kubevip-svc-%d", i)
	}
	return keys
}

func TestPlacementSpreadsServicesCreatedOneByOne(t *testing.T) {
	c := newPlacementCluster(t, "a", "b", "c")
	keys := placementKeys(9)
	start := time.Now()
	for i, key := range keys {
		c.joinAll(key)
		count := c.settle(keys[:i+1])
		lowest, highest := len(keys), 0
		for _, node := range []string{"a", "b", "c"} {
			lowest, highest = min(lowest, count[node]), max(highest, count[node])
		}
		if highest-lowest > 1 {
			t.Fatalf("after %d Services the nodes lead %v", i+1, count)
		}
	}
	// Each Lease must be taken by its target, well before the one-lease-duration fallback.
	if elapsed := time.Since(start); elapsed > time.Duration(len(keys))*placementTestLease/2 {
		t.Fatalf("placing %d Leases took %s; the fallback placed them, not the targets", len(keys), elapsed)
	}
}

func TestPlacementSpreadsServicesCreatedTogether(t *testing.T) {
	c := newPlacementCluster(t, "a", "b", "c")
	keys := placementKeys(6)
	c.joinAll(keys...)
	if count, want := c.settle(keys), map[string]int{"a": 2, "b": 2, "c": 2}; !maps.Equal(count, want) {
		t.Fatalf("nodes lead %v, want %v", count, want)
	}
}

func TestPlacementHandsALostNodesLeasesToTheLeastLoaded(t *testing.T) {
	c := newPlacementCluster(t, "a", "b", "c")
	keys := placementKeys(6)
	c.joinAll(keys...)
	c.settle(keys)

	// a shuts down: its electors release its Leases and its member Lease goes.
	c.views["a"].stop()
	delete(c.views, "a")
	c.mu.Lock()
	for key, node := range c.holders {
		if node == "a" {
			delete(c.holders, key)
		}
	}
	c.mu.Unlock()
	if count, want := c.settle(keys), map[string]int{"b": 3, "c": 3}; !maps.Equal(count, want) {
		t.Fatalf("after a left the nodes lead %v, want %v", count, want)
	}
}

func TestPlacementFallsBackWhenTheTargetDoesNotTake(t *testing.T) {
	c := newPlacementCluster(t, "a", "b")
	key := "default/kubevip-svc"
	a, b := c.views["a"], c.views["b"]
	a.campaign(key)
	b.campaign(key)
	c.eventually("a is the target", func() bool { return a.allow(key) })
	if b.allow(key) {
		t.Fatal("b may take a Lease whose target is a")
	}
	// a never takes it.
	start := time.Now()
	c.eventually("b may take it after a lease duration", func() bool { return b.allow(key) })
	if waited := time.Since(start); waited < placementTestLease-300*time.Millisecond {
		t.Fatalf("b was let in after %s, want about %s", waited, placementTestLease)
	}
}

func TestPlacementFailsOpenWithoutItsMemberLease(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("leases are forbidden")
	})
	v := newPlacementView(client, placementConfig{node: "a", member: placementMemberPrefix + "a", namespace: "kube-system",
		leaseDuration: time.Second, settle: 50 * time.Millisecond})
	t.Cleanup(v.stop)
	v.campaign("default/kubevip-svc")
	if v.allow("default/kubevip-svc") {
		t.Fatal("allowed at once with no member Lease")
	}
	time.Sleep(1200 * time.Millisecond)
	if !v.allow("default/kubevip-svc") {
		t.Fatal("still gated a lease duration after the member Lease could not be written")
	}
}

func TestPlacementStopReleasesTheMemberLease(t *testing.T) {
	c := newPlacementCluster(t, "a", "b")
	key := "default/kubevip-svc"
	a, b := c.views["a"], c.views["b"]
	a.campaign(key)
	b.campaign(key)
	c.eventually("a is the target", func() bool { return a.allow(key) })
	a.stop()
	delete(c.views, "a")
	start := time.Now()
	c.eventually("b becomes the target", func() bool { return b.allow(key) })
	if waited := time.Since(start); waited > placementTestLease/2 {
		t.Fatalf("b became the target after %s; a's member Lease was not released", waited)
	}
}

func TestPlacedCampaignReportsLeadershipAndCallsThrough(t *testing.T) {
	c := newPlacementCluster(t, "a")
	v := c.views["a"]
	id := lease.NewID("kubernetes", "default", "kubevip-svc")
	key := id.NamespacedName()
	started, stopped := 0, 0
	run := &election.RunConfig{LeaseID: id,
		OnStartedLeading: func(context.Context) { started++ },
		OnStoppedLeading: func() { stopped++ },
	}
	placed, withdraw := placedCampaign(v, run)
	if run.Allow != nil {
		t.Fatal("the caller's RunConfig was changed")
	}
	c.eventually("the only candidate becomes the target", placed.Allow)

	leads := func() bool { v.mu.Lock(); defer v.mu.Unlock(); return v.leading[key] }
	placed.OnStartedLeading(context.Background())
	if started != 1 || !leads() {
		t.Fatalf("after OnStartedLeading: original called %d times, leading=%t", started, leads())
	}
	placed.OnStoppedLeading()
	if stopped != 1 || leads() {
		t.Fatalf("after OnStoppedLeading: original called %d times, leading=%t", stopped, leads())
	}
	withdraw()
	v.mu.Lock()
	_, campaigning := v.campaigning[key]
	v.mu.Unlock()
	if campaigning {
		t.Fatal("still a candidate after the campaign ended")
	}
}

func TestPlacementWaitPlacedReturnsOnceThereIsATarget(t *testing.T) {
	c := newPlacementCluster(t, "a", "b")
	v := c.views["b"]
	c.views["a"].campaign("default/kubevip-svc")
	v.campaign("default/kubevip-svc")
	start := time.Now()
	if !v.waitPlaced(context.Background(), "default/kubevip-svc") {
		t.Fatal("waitPlaced() = false with a live context")
	}
	if waited := time.Since(start); waited < v.cfg.settle || waited > placementTestLease/2 {
		t.Fatalf("waited %s, want a little over the settle time %s", waited, v.cfg.settle)
	}
	if !c.views["a"].allow("default/kubevip-svc") && !v.allow("default/kubevip-svc") {
		t.Fatal("no node may take the Lease right after it was placed")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v.campaign("default/kubevip-other")
	if v.waitPlaced(ctx, "default/kubevip-other") {
		t.Fatal("waitPlaced() = true after the context ended")
	}
}

// A node that was refused a Lease when the Service was created must not use that old refusal to
// take the Lease the moment its leader is lost.
func TestPlacementFallbackCountsFromWhenTheLeaseWasLastLed(t *testing.T) {
	c := newPlacementCluster(t, "a", "b", "c")
	key := "default/kubevip-svc"
	a, b, cc := c.views["a"], c.views["b"], c.views["c"]
	// b and c already lead one Lease each, so a is the target of the new one.
	for i, v := range []*placementView{b, cc} {
		own := fmt.Sprintf("default/kubevip-own-%d", i)
		campaign := v.campaign(own)
		c.eventually("the node gets its own Lease", func() bool { return v.allow(own) })
		campaign.setLeading(true)
	}
	c.joinAll(key)
	c.eventually("a is the target", func() bool { return a.allow(key) })
	if b.allow(key) || cc.allow(key) {
		t.Fatal("a non-target was let in")
	}
	c.lead("a", key)
	time.Sleep(placementTestLease + 200*time.Millisecond) // longer than the fallback

	// a goes away. b becomes the placer and hands the Lease to one of b and c.
	a.stop()
	delete(c.views, "a")
	c.eventually("the Lease has a new target", func() bool { return b.allow(key) || cc.allow(key) })
	if b.allow(key) && cc.allow(key) {
		t.Fatal("both remaining nodes may take the Lease: the fallback used a refusal from before it was led")
	}
}

// A Service update or an endpoint flap starts a new campaign for a Lease while the previous one
// is still releasing it. What the old campaign reports afterwards must not undo the new one.
func TestPlacementOldCampaignCannotUndoItsReplacement(t *testing.T) {
	c := newPlacementCluster(t, "a")
	v := c.views["a"]
	key := "default/kubevip-svc"
	old := v.campaign(key)
	c.eventually("the only candidate becomes the target", func() bool { return v.allow(key) })
	old.setLeading(true)

	replacement := v.campaign(key)
	old.setLeading(false)
	old.withdraw()
	c.eventually("the replacement may take the Lease", func() bool { return v.allow(key) })
	replacement.setLeading(true)

	// client-go reports OnStartedLeading from its own goroutine, possibly after the campaign ended.
	replacement.withdraw()
	replacement.setLeading(true)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.leading[key] || len(v.campaigning) != 0 {
		t.Fatalf("after the last campaign ended: leading=%t campaigning=%v", v.leading[key], v.campaigning)
	}
}

// A Lease held by an instance without placement is opened to any candidate, so that candidates
// take it as soon as that holder is gone.
func TestPlacementOpensALeaseItsTargetCannotTake(t *testing.T) {
	c := newPlacementCluster(t, "a", "b")
	key := "default/kubevip-svc"
	c.joinAll(key)
	a, b := c.views["a"], c.views["b"]
	c.eventually("a is the target", func() bool { return a.allow(key) })
	// Nobody reports leading: the Lease is held outside placement.
	c.eventually("both may take it once the placer gave up", func() bool { return a.allow(key) && b.allow(key) })
	if !b.waitPlaced(context.Background(), key) {
		t.Fatal("waitPlaced() = false for an open Lease")
	}
}
