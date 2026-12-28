package worker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
)

func newReleaseActions(ctx context.Context, release func(context.Context) error) *globalServiceActions {
	return &globalServiceActions{Common: &Common{config: &kubevip.Config{NodeName: "node-a", LeaderElectionType: "kubernetes"}},
		ctx: ctx, release: release}
}

// A crashed leader leaves its VIP in the kernel. If a peer takes the Lease before
// this node returns, only the new-leader notification can trigger the cleanup.
func TestFollowerReleasesAddressesAfterForeignLeader(t *testing.T) {
	for _, test := range []struct {
		name     string
		identity string
		change   func(*kubevip.Config)
		failures int
		want     int
	}{
		{name: "foreign leader", identity: "node-b", want: 1},
		{name: "API failures are retried", identity: "node-b", failures: 3, want: 4},
		{name: "this node leads", identity: "node-a", want: 0},
		{name: "etcd ownership is not visible", identity: "node-b", want: 0,
			change: func(c *kubevip.Config) { c.LeaderElectionType = "etcd" }},
		{name: "on-demand Service elections may hold VIPs", identity: "node-b", want: 0,
			change: func(c *kubevip.Config) { c.PerServiceElectionOnDemand = true }},
		{name: "preserved VIPs stay", identity: "node-b", want: 0,
			change: func(c *kubevip.Config) { c.PreserveVIPOnLeadershipLoss = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				actions := newReleaseActions(t.Context(), func(context.Context) error {
					if calls++; calls <= test.failures {
						return errors.New("API unavailable")
					}
					return nil
				})
				if test.change != nil {
					test.change(actions.config)
				}
				actions.OnNewLeader(test.identity)
				if calls != test.want {
					t.Fatalf("release attempts = %d, want %d", calls, test.want)
				}
			})
		})
	}
}

// Leadership must not start while a release can still delete an address, and a
// late notification must not start one afterwards.
func TestLeadershipWaitsForFollowerRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls, finish := 0, make(chan struct{})
		actions := newReleaseActions(t.Context(), func(ctx context.Context) error {
			calls++
			<-ctx.Done()
			<-finish // the kernel request in flight ignores the context
			return ctx.Err()
		})
		go actions.OnNewLeader("node-b")
		synctest.Wait()
		go actions.OnNewLeader("node-c") // must join the running release, not add another
		synctest.Wait()

		stopped := false
		actions.svcProcessor, actions.killFunc = nil, func() {}
		go func() {
			// The nil processor panics at the point where the services watcher would start.
			defer func() { _ = recover(); stopped = true }()
			actions.OnStartedLeading(t.Context())
		}()
		synctest.Wait()
		if stopped {
			t.Fatal("services watcher started while a release was running")
		}
		close(finish)
		synctest.Wait()
		if !stopped {
			t.Fatal("leadership still waits for a finished release")
		}
		actions.OnNewLeader("node-b")
		if calls != 1 {
			t.Fatalf("release calls = %d, want 1", calls)
		}
	})
}

func TestFollowerReleaseStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		actions := newReleaseActions(ctx, func(context.Context) error { return errors.New("API unavailable") })
		done := make(chan struct{})
		go func() {
			defer close(done)
			actions.OnNewLeader("node-b")
		}()
		synctest.Wait()
		cancel()
		<-done
	})
}

// A half-open API connection must not block the cleanup forever.
func TestFollowerReleaseRetriesAfterHungRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		actions := newReleaseActions(t.Context(), func(ctx context.Context) error {
			if calls++; calls > 1 {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		})
		actions.OnNewLeader("node-b")
		if calls != 2 {
			t.Fatalf("release attempts = %d, want 2", calls)
		}
	})
}
