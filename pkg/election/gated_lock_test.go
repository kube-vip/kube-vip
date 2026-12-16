package election

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

type recordingLock struct {
	resourcelock.Interface
	record  resourcelock.LeaderElectionRecord
	creates int
	updates int
}

func (r *recordingLock) Get(context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	rec := r.record
	return &rec, nil, nil
}
func (r *recordingLock) Create(_ context.Context, ler resourcelock.LeaderElectionRecord) error {
	r.creates++
	r.record = ler
	return nil
}
func (r *recordingLock) Update(_ context.Context, ler resourcelock.LeaderElectionRecord) error {
	r.updates++
	r.record = ler
	return nil
}
func (r *recordingLock) Identity() string { return "a" }

func TestGatedLockBlocksTakingOnly(t *testing.T) {
	ctx := context.Background()
	inner := &recordingLock{record: resourcelock.LeaderElectionRecord{HolderIdentity: "b"}}
	allowed := false
	lock := newGatedLock(inner, func() bool { return allowed })

	if err := lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); !errors.Is(err, errNotTarget) {
		t.Fatalf("create while not the target: %v", err)
	}
	if _, _, err := lock.Get(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); !errors.Is(err, errNotTarget) {
		t.Fatalf("taking b's lease while not the target: %v", err)
	}
	if inner.creates+inner.updates != 0 {
		t.Fatalf("refused writes reached the API: %d creates, %d updates", inner.creates, inner.updates)
	}

	allowed = true
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); err != nil {
		t.Fatalf("taking as the target: %v", err)
	}
	allowed = false
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); err != nil {
		t.Fatalf("renewing a held lease: %v", err)
	}
	if err := lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); err != nil {
		t.Fatalf("recreating a held lease that was deleted: %v", err)
	}
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{}); err != nil {
		t.Fatalf("releasing a held lease: %v", err)
	}
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a"}); !errors.Is(err, errNotTarget) {
		t.Fatalf("taking again after the release while not the target: %v", err)
	}
}

// Two real electors on one lease: only the target takes it, a holder keeps it even when the
// target changes, and the new target takes it as soon as the holder lets go.
func TestGatedElectionFollowsTarget(t *testing.T) {
	client := fake.NewSimpleClientset()
	var target atomic.Value
	target.Store("b")
	var mu sync.Mutex
	leading := map[string]bool{}
	run := func(ctx context.Context, id string) {
		lock := &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: "kubevip-files", Namespace: "default"},
			Client:     client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: id},
		}
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock:            newGatedLock(lock, func() bool { return target.Load() == id }),
			ReleaseOnCancel: true,
			LeaseDuration:   2 * time.Second,
			RenewDeadline:   time.Second,
			RetryPeriod:     100 * time.Millisecond,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(context.Context) { mu.Lock(); leading[id] = true; mu.Unlock() },
				OnStoppedLeading: func() { mu.Lock(); leading[id] = false; mu.Unlock() },
			},
		})
	}
	is := func(id string) bool { mu.Lock(); defer mu.Unlock(); return leading[id] }
	eventually := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	ctxA, stopA := context.WithCancel(context.Background())
	ctxB, stopB := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { stopA(); stopB(); wg.Wait() })
	wg.Go(func() { run(ctxA, "a") })
	wg.Go(func() { run(ctxB, "b") })

	eventually("b leads", func() bool { return is("b") })
	target.Store("a")
	time.Sleep(time.Second)
	if is("a") || !is("b") {
		t.Fatal("a target change moved a held lease")
	}
	stopB()
	eventually("a takes the released lease", func() bool { return is("a") })
}
