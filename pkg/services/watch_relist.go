package services

import (
	"context"
	"errors"
	log "log/slog"
	"math"
	"time"

	"github.com/kube-vip/kube-vip/pkg/utils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
)

// watchRelistBackoff bounds the delay between watch restarts.
var watchRelistBackoff = wait.Backoff{Duration: time.Second, Factor: 2, Jitter: 0.1, Steps: math.MaxInt32, Cap: 30 * time.Second}

// relayWatch forwards events from successive watchers created by start. A
// RetryWatcher ends for good on a rejected 401/403 re-watch or an in-stream
// 410 Gone; such an end, or a closed stream, restarts the watch (relist=true)
// with bounded backoff, so consumers and their Service contexts stay alive.
// Only a PanicError from start or a non-Status watch error is returned.
func relayWatch(ctx context.Context, label string, out chan<- watch.Event,
	start func(relist bool) (watch.Interface, error), observe func(watch.Event)) error {
	backoff := watchRelistBackoff
	for relist := false; ; relist = true {
		w, err := start(relist)
		if err == nil {
			var progressed bool
			progressed, err = forwardWatch(ctx, w, out, observe)
			w.Stop()
			if progressed {
				backoff = watchRelistBackoff
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if utils.IsPanicError(err) {
			return err
		}
		delay := backoff.Step()
		log.Warn("watch ended, relisting after backoff", "watch", label, "err", err, "retryAfter", delay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

func forwardWatch(ctx context.Context, w watch.Interface, out chan<- watch.Event, observe func(watch.Event)) (bool, error) {
	progressed := false
	for {
		select {
		case <-ctx.Done():
			return progressed, ctx.Err()
		case event, ok := <-w.ResultChan():
			if !ok {
				return progressed, errors.New("watch channel closed")
			}
			if event.Type == watch.Error {
				err := utils.WatchError(event.Object)
				var status apierrors.APIStatus
				if errors.As(err, &status) {
					return progressed, err
				}
				return progressed, utils.WrapPanicError(err, "watch failed")
			}
			progressed = true
			if observe != nil {
				observe(event)
			}
			select {
			case out <- event:
			case <-ctx.Done():
				return progressed, ctx.Err()
			}
		}
	}
}
