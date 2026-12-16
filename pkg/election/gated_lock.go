package election

import (
	"context"
	"errors"
	"sync"

	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

var errNotTarget = errors.New("not the placement target for this Lease")

// gatedLock takes a Lease only when allow says so. The elector keeps running and reading the
// Lease on every candidate, so a Lease left by a dead holder is still taken one lease duration
// after it stopped renewing, not one duration after the target started watching it.
// Renewals and the release by the holder itself always pass.
type gatedLock struct {
	resourcelock.Interface
	allow func() bool

	mu     sync.Mutex
	holder string
}

func newGatedLock(lock resourcelock.Interface, allow func() bool) *gatedLock {
	return &gatedLock{Interface: lock, allow: allow}
}

func (l *gatedLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Interface.Get(ctx)
	if err == nil {
		l.setHolder(record.HolderIdentity)
	}
	return record, raw, err
}

func (l *gatedLock) Create(ctx context.Context, ler resourcelock.LeaderElectionRecord) error {
	// The holder recreates a Lease that was deleted under it without asking.
	if l.lastHolder() != l.Identity() && !l.allow() {
		return errNotTarget
	}
	if err := l.Interface.Create(ctx, ler); err != nil {
		return err
	}
	l.setHolder(ler.HolderIdentity)
	return nil
}

func (l *gatedLock) Update(ctx context.Context, ler resourcelock.LeaderElectionRecord) error {
	if l.lastHolder() != l.Identity() && !l.allow() {
		return errNotTarget
	}
	if err := l.Interface.Update(ctx, ler); err != nil {
		return err
	}
	l.setHolder(ler.HolderIdentity)
	return nil
}

func (l *gatedLock) setHolder(h string) {
	l.mu.Lock()
	l.holder = h
	l.mu.Unlock()
}

func (l *gatedLock) lastHolder() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holder
}
