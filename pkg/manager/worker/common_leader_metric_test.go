package worker

import (
	"context"
	"sync"
	"testing"

	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The global services callback (ServicesWatcher) blocks for the whole
// leadership. kube_vip_is_leader and the transition counter must be published
// before it, not after it returns, or the holder reports 0 while it leads.
func TestLeaderMetricSetBeforeBlockingCallback(t *testing.T) {
	const node = "node-metric"
	api := newRetainTestAPI(t)
	manager := &election.Manager{KubernetesClient: api.client}
	isLeader := metrics.IsLeader.WithLabelValues(node, retainTestLease)
	transitionsTotal := metrics.LeaderTransitionsTotal.WithLabelValues(retainTestLease)
	before := testutil.ToFloat64(transitionsTotal)

	m := startGlobalMember(t, api.client, manager, retainTestConfig(node, retainTestL), true)
	m.waitStarted(t, retainTestL) // callback is running and blocks until cancel

	if got := testutil.ToFloat64(isLeader); got != 1 {
		t.Errorf("kube_vip_is_leader during blocking callback = %v, want 1", got)
	}
	if got := testutil.ToFloat64(transitionsTotal) - before; got != 1 {
		t.Errorf("leader transitions during blocking callback grew by %v, want 1", got)
	}

	m.stop(t)
	if got := testutil.ToFloat64(isLeader); got != 0 {
		t.Errorf("kube_vip_is_leader after leadership ended = %v, want 0", got)
	}
	if got := testutil.ToFloat64(transitionsTotal) - before; got != 1 {
		t.Errorf("leader transitions after stop grew by %v, want 1", got)
	}
}

func TestGlobalLeadershipLateStartAfterStop(t *testing.T) {
	config := retainTestConfig("late-start", retainTestL)
	id := lease.NewID(config.LeaderElectionType, "kube-system", retainTestLease)
	obj, _ := lease.NewManager().Acquire(t.Context(), id, "svcs0", lease.StaticVIPProvider(nil))
	actions := &retainActions{started: make(chan struct{})}
	var workers sync.WaitGroup
	run := &election.RunConfig{Config: config, LeaseID: id}
	setGlobalLeadershipCallbacks(run, obj.JoinElection().Session, actions, &workers)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// client-go can dispatch start asynchronously and deliver stop before it runs.
	run.OnStoppedLeading()
	run.OnStartedLeading(ctx)
	workers.Wait()
	if got := testutil.ToFloat64(metrics.IsLeader.WithLabelValues(config.NodeName, id.Name())); got != 0 {
		t.Errorf("stopped campaign reports is_leader=%v", got)
	}
	select {
	case <-actions.started:
		t.Error("stopped campaign started services")
	default:
	}
}
