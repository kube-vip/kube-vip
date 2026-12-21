package providers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// TestCreateRetryWatcherKeepsRetryingOnGoneAtOpen pins the upstream behaviour
// for CreateRetryWatcher consumers such as the WireGuard control-plane
// endpoint watcher: a 410 Gone when a watch is reopened must not end the
// watcher (only Relist watchers turn it into a terminal event).
func TestCreateRetryWatcherKeepsRetryingOnGoneAtOpen(t *testing.T) {
	var goneReplies atomic.Int32
	retried := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch rv := r.URL.Query().Get("resourceVersion"); {
		case rv == "":
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, `{"type":"BOOKMARK","object":{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSlice","metadata":{"resourceVersion":"5"}}}`)
		case goneReplies.Add(1) <= 2:
			w.WriteHeader(http.StatusGone)
			_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","message":"too old","reason":"Gone","code":410}`)
		default:
			retried <- struct{}{}
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)
	clientSet, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, provider := range []Provider{NewEndpointslices(), NewEndpoints()} {
		goneReplies.Store(0)
		rw, err := provider.CreateRetryWatcher(ctx, clientSet, &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"}})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-retried:
		case event, ok := <-rw.ResultChan():
			t.Fatalf("%s: watcher delivered %v (open=%t) instead of retrying after 410", provider.GetLabel(), event, ok)
		case <-time.After(15 * time.Second):
			t.Fatalf("%s: watcher did not retry after 410 at open", provider.GetLabel())
		}
		rw.Stop()
	}
}
