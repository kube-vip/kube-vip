package debouncer

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
)

func serviceEvent(eventType watch.EventType, name string) watch.Event {
	return watch.Event{Type: eventType, Object: &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}}
}

func startTestDebouncer(t *testing.T, debounce string) (chan watch.Event, *debouncer) {
	t.Helper()
	input := make(chan watch.Event)
	d, err := New(input, debounce)
	if err != nil || d == nil {
		t.Fatalf("New() = %v, %v", d, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = d.Start(ctx) }()
	return input, d
}

func TestFlushDeliversPendingEventBeforeReturning(t *testing.T) {
	input, d := startTestDebouncer(t, "10s")
	input <- serviceEvent(watch.Modified, "example")

	got := make(chan watch.Event, 1)
	go func() { got <- <-d.Output() }()
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	select {
	case event := <-got:
		if event.Type != watch.Modified {
			t.Fatalf("flushed event = %s, want Modified", event.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("Flush returned without delivering the pending event")
	}
}

func TestDeletedForUnknownObjectIsDelivered(t *testing.T) {
	input, d := startTestDebouncer(t, "200ms")
	input <- serviceEvent(watch.Deleted, "never-seen")
	select {
	case event := <-d.Output():
		if event.Type != watch.Deleted {
			t.Fatalf("event = %s, want Deleted", event.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Deleted event for an object unknown to the debouncer was dropped")
	}
}

// TestFlushDoesNotBlockShutdownWithoutConsumer: nobody receives from Output
// while Flush is delivering a pending event. Cancelling the context or calling
// Stop must release the blocked worker so Start returns.
func TestFlushDoesNotBlockShutdownWithoutConsumer(t *testing.T) {
	for name, shutdown := range map[string]func(cancel context.CancelFunc, d *debouncer){
		"context cancelled": func(cancel context.CancelFunc, _ *debouncer) { cancel() },
		"Stop called":       func(_ context.CancelFunc, d *debouncer) { d.Stop() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := make(chan watch.Event)
				d, err := New(input, "1h")
				if err != nil || d == nil {
					t.Fatalf("New() = %v, %v", d, err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				// Let a still-blocked worker exit, so a failure is reported
				// as a test failure and not as a deadlocked bubble.
				defer func() {
					cancel()
					for range d.Output() {
					}
				}()
				started := make(chan error, 1)
				go func() { started <- d.Start(ctx) }()
				input <- serviceEvent(watch.Modified, "example")

				flushed := make(chan error, 1)
				go func() { flushed <- d.Flush(ctx) }()
				// Every goroutine is now blocked: the worker is in the send to Output.
				synctest.Wait()
				select {
				case err := <-flushed:
					t.Fatalf("Flush returned %v without a consumer", err)
				default:
				}

				shutdown(cancel, d)
				synctest.Wait()
				select {
				case <-started:
				default:
					t.Fatal("Start still blocked: flush worker did not abandon the send to Output")
				}
				cancel()
				synctest.Wait()
				select {
				case <-flushed:
				default:
					t.Fatal("Flush still blocked after shutdown")
				}
			})
		})
	}
}
