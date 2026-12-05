package utils

import (
	"errors"
	"net/http"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

func TestGoneAsWatchError(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "", nil)
	if w, err := GoneAsWatchError(nil, forbidden); w != nil || err != forbidden {
		t.Fatalf("GoneAsWatchError(403) = %v, %v; want passthrough", w, err)
	}
	for _, opening := range []error{
		apierrors.NewGone("too old"),
		apierrors.NewResourceExpired("expired"),
		WrapPanicError(apierrors.NewGone("too old"), "watch failed after retries"),
	} {
		w, err := GoneAsWatchError(nil, opening)
		if err != nil || w == nil {
			t.Fatalf("GoneAsWatchError(%v) = %v, %v; want in-stream event", opening, w, err)
		}
		event := <-w.ResultChan()
		var status apierrors.APIStatus
		if event.Type != watch.Error || !errors.As(WatchError(event.Object), &status) || status.Status().Code != http.StatusGone {
			t.Fatalf("event = %#v, want 410 watch.Error", event)
		}
		w.Stop()
	}
}
