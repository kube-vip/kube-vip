package services

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/endpoints/providers"
	"github.com/kube-vip/kube-vip/pkg/instance"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/servicecontext"
	"github.com/kube-vip/kube-vip/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// terminalWatchCases are the watch failures that must lead to a relist:
// 401/403 when a re-watch is rejected and an in-stream 410 Gone end a client-go
// RetryWatcher; a 410 Gone on re-watch would make it retry the stale
// resourceVersion forever.
var terminalWatchCases = []struct {
	name     string
	code     int
	reason   metav1.StatusReason
	inStream bool
}{
	{"401 Unauthorized", http.StatusUnauthorized, metav1.StatusReasonUnauthorized, false},
	{"403 Forbidden", http.StatusForbidden, metav1.StatusReasonForbidden, false},
	{"410 Gone in stream", http.StatusGone, metav1.StatusReasonGone, true},
	{"410 Gone on watch open", http.StatusGone, metav1.StatusReasonGone, false},
}

func statusJSON(code int, reason metav1.StatusReason) string {
	return fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","message":"injected %d","reason":%q,"code":%d}`,
		code, reason, code)
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprint(w, statusJSON(code, reason))
}

func writeWatchEvents(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	for _, line := range lines {
		_, _ = fmt.Fprintln(w, line)
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func trackedLBService(name, uid, rv, address string) *v1.Service {
	return &v1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid), ResourceVersion: rv,
			Annotations: map[string]string{kubevip.LoadbalancerIPAnnotation: address}},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster},
	}
}

func newTestClientSet(t *testing.T, handler http.HandlerFunc) *kubernetes.Clientset {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	clientSet, err := kubernetes.NewForConfig(&rest.Config{
		Host:          server.URL,
		ContentConfig: rest.ContentConfig{ContentType: "application/json"},
	})
	if err != nil {
		t.Fatalf("create Kubernetes client: %v", err)
	}
	return clientSet
}

func shortenWatchAuthRetry(t *testing.T) {
	t.Helper()
	previous := utils.WatchAuthRetryBackoff
	utils.WatchAuthRetryBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: 1}
	t.Cleanup(func() { utils.WatchAuthRetryBackoff = previous })
}

// TestServicesWatcherRelistsAfterForbidden: a terminal Services watch error must
// relist with backoff instead of returning a PanicError (which makes the manager
// call sm.Kill and drop every VIP). Service contexts (workers and Leases) must
// survive, and the relisted set must replace the stale one.
func TestServicesWatcherRelistsAfterForbidden(t *testing.T) {
	shortenWatchAuthRetry(t)
	for _, tc := range terminalWatchCases {
		t.Run(tc.name, func(t *testing.T) {
			svcA := trackedLBService("svc-a", "uid-a", "10", "192.0.2.10")
			svcB := trackedLBService("svc-b", "uid-b", "11", "192.0.2.11")
			rawA, err := json.Marshal(svcA)
			if err != nil {
				t.Fatal(err)
			}
			rawB, err := json.Marshal(svcB)
			if err != nil {
				t.Fatal(err)
			}
			var lists atomic.Int32
			relisted := make(chan string, 8)
			clientSet := newTestClientSet(t, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				rv := query.Get("resourceVersion")
				if query.Get("watch") != "true" {
					if lists.Add(1) == 1 {
						// RBAC is still unavailable on the first relist: back off and retry.
						writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"kind":"ServiceList","apiVersion":"v1","metadata":{"resourceVersion":"100"},"items":[%s]}`,
						rawA)
					return
				}
				switch rv {
				case "":
					events := []string{
						fmt.Sprintf(`{"type":"ADDED","object":%s}`, rawA),
						fmt.Sprintf(`{"type":"ADDED","object":%s}`, rawB),
					}
					if tc.inStream {
						events = append(events, fmt.Sprintf(`{"type":"ERROR","object":%s}`, statusJSON(tc.code, tc.reason)))
					}
					// Otherwise the stream ends and the RetryWatcher re-watch from "11" is rejected.
					writeWatchEvents(w, events...)
				case "11":
					writeStatus(w, tc.code, tc.reason)
				default:
					relisted <- rv
					<-r.Context().Done()
				}
			})

			processor, err := NewServicesProcessor(&kubevip.Config{DebounceTime: "0s"}, nil, clientSet, clientSet,
				nil, nil, nil, nil, lease.NewManager(), nil)
			if err != nil {
				t.Fatalf("NewServicesProcessor() error = %v", err)
			}
			// Model the two already-running Services before the watch disconnects.
			processor.ServiceInstances = []*instance.Instance{
				{ServiceUID: svcA.UID, ServiceSnapshot: svcA, AddCalled: true},
				{ServiceUID: svcB.UID, ServiceSnapshot: svcB, AddCalled: true},
			}
			originalA := processor.ServiceInstances[0]
			processor.refreshOwnedServiceVIPs()
			if got := processor.OwnedServiceVIPs(); !slices.Equal(got, []string{"192.0.2.10", "192.0.2.11"}) {
				t.Fatalf("owned VIPs before outage = %v", got)
			}
			ctxA := publishTestServiceContext(processor, svcA)
			ctxB := publishTestServiceContext(processor, svcB)
			ctxA.StartWatching()
			ctxB.StartWatching()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- processor.ServicesWatcher(ctx, func(*servicecontext.Context, *v1.Service, *sync.WaitGroup) error {
					return nil
				}, false)
			}()

			select {
			case rv := <-relisted:
				if rv != "100" {
					t.Fatalf("watch after relist resourceVersion = %q, want 100", rv)
				}
			case err := <-done:
				t.Fatalf("ServicesWatcher returned instead of relisting: %v (panic=%t)", err, utils.IsPanicError(err))
			case <-time.After(15 * time.Second):
				t.Fatal("ServicesWatcher did not relist after the terminal watch error")
			}
			if got := lists.Load(); got != 2 {
				t.Fatalf("Service List calls = %d, want 2 (one failed, one with backoff)", got)
			}

			select {
			case <-ctxB.Ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("Service deleted during the outage was not removed after relist")
			}
			if ctxA.Ctx.Err() != nil {
				t.Fatal("relist cancelled the context (workers/Lease) of a Service that still exists")
			}
			// Cancellation starts cleanup. Wait for the worker to publish its inventory.
			err = wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
				return slices.Equal(processor.OwnedServiceVIPs(), []string{"192.0.2.10"}), nil
			})
			if err != nil {
				t.Fatalf("waiting for Service inventory after relist: %v", err)
			}
			if processor.findServiceInstance(svcA) != originalA || processor.findServiceInstance(svcB) != nil {
				t.Fatal("relist replaced the surviving instance or retained the deleted instance")
			}
			if got := processor.OwnedServiceVIPs(); !slices.Equal(got, []string{"192.0.2.10"}) {
				t.Fatalf("owned VIPs after relist = %v, want only svc-a", got)
			}

			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("ServicesWatcher() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ServicesWatcher did not stop")
			}
		})
	}
}

func endpointSliceJSON(name, rv, address string) string {
	return endpointSliceReadyJSON(name, rv, address, true)
}

func endpointSliceReadyJSON(name, rv, address string, ready bool) string {
	return fmt.Sprintf(`{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSlice","metadata":{"name":%q,"namespace":"default","resourceVersion":%q,"labels":{"kubernetes.io/service-name":"svc-a"}},"addressType":"IPv4","endpoints":[{"addresses":[%q],"conditions":{"ready":%t,"serving":%t}}]}`,
		name, rv, address, ready, ready)
}

// recordingProvider reports the endpoint set each time reconcile evaluates it.
// The watcher goroutine is the only caller, so the test reads no provider state.
type recordingProvider struct {
	providers.Provider
	mu      sync.Mutex
	counts  []int
	applied chan []string
}

func (r *recordingProvider) GetAllEndpoints() ([]string, error) {
	endpoints, err := r.Provider.GetAllEndpoints()
	sorted := append([]string{}, endpoints...)
	sort.Strings(sorted)
	r.mu.Lock()
	r.counts = append(r.counts, len(sorted))
	r.mu.Unlock()
	r.applied <- sorted
	return endpoints, err
}

// TestEndpointsWatcherRelistsAfterGone: a terminal EndpointSlice watch error must
// relist instead of returning a PanicError (which cancels the shared watcher
// context and stops every Service), keep this Service's context, and replace
// the provider's slices with the List snapshot. Replacing every slice must not
// pass through an empty endpoint set (that would tear the Service down).
func TestEndpointsWatcherRelistsAfterGone(t *testing.T) {
	type scenario struct {
		name     string
		code     int
		reason   metav1.StatusReason
		inStream bool
		initial  []string // slice JSON before the outage
		snapshot []string // slice JSON returned by the relist
		want     []string
	}
	both := []string{endpointSliceJSON("slice-a", "3", "10.0.0.1"), endpointSliceJSON("slice-b", "4", "10.0.0.2")}
	var scenarios []scenario
	for _, tc := range terminalWatchCases {
		scenarios = append(scenarios, scenario{tc.name, tc.code, tc.reason, tc.inStream, both,
			[]string{endpointSliceJSON("slice-c", "7", "10.0.0.3")}, []string{"10.0.0.3"}})
	}
	scenarios = append(scenarios,
		scenario{"empty List after 410 Gone", http.StatusGone, metav1.StatusReasonGone, true, both,
			nil, []string{}},
		// The only usable endpoint moves from slice-a to slice-b; replaying the
		// two Modified events one by one would evaluate an empty set in between.
		scenario{"readiness moves between existing slices", http.StatusGone, metav1.StatusReasonGone, true,
			[]string{endpointSliceReadyJSON("slice-a", "3", "10.0.0.1", true), endpointSliceReadyJSON("slice-b", "4", "10.0.0.2", false)},
			[]string{endpointSliceReadyJSON("slice-a", "5", "10.0.0.1", false), endpointSliceReadyJSON("slice-b", "6", "10.0.0.2", true)},
			[]string{"10.0.0.2"}})

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			var lists, watchesAt4 atomic.Int32
			clientSet := newTestClientSet(t, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Get("watch") != "true" {
					w.Header().Set("Content-Type", "application/json")
					if lists.Add(1) == 1 {
						_, _ = fmt.Fprintf(w, `{"kind":"EndpointSliceList","apiVersion":"discovery.k8s.io/v1","metadata":{"resourceVersion":"4"},"items":[%s]}`,
							strings.Join(tc.initial, ","))
						return
					}
					_, _ = fmt.Fprintf(w, `{"kind":"EndpointSliceList","apiVersion":"discovery.k8s.io/v1","metadata":{"resourceVersion":"100"},"items":[%s]}`,
						strings.Join(tc.snapshot, ","))
					return
				}
				switch rv := query.Get("resourceVersion"); rv {
				case "4":
					if watchesAt4.Add(1) == 1 {
						if tc.inStream {
							writeWatchEvents(w, fmt.Sprintf(`{"type":"ERROR","object":%s}`, statusJSON(tc.code, tc.reason)))
						} else {
							// The stream ends; the RetryWatcher re-watch from "4" is rejected.
							writeWatchEvents(w)
						}
						return
					}
					writeStatus(w, tc.code, tc.reason)
				case "100":
					<-r.Context().Done()
				default:
					t.Errorf("unexpected EndpointSlice watch resourceVersion %q", rv)
					<-r.Context().Done()
				}
			})

			processor, err := NewServicesProcessor(&kubevip.Config{DebounceTime: "0s"}, nil, clientSet, clientSet,
				nil, nil, nil, nil, lease.NewManager(), nil)
			if err != nil {
				t.Fatalf("NewServicesProcessor() error = %v", err)
			}
			service := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc-a", Namespace: "default", UID: "uid-a"},
				Spec: v1.ServiceSpec{ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster}}
			svcCtx := servicecontext.New(t.Context())
			var watcherCancelled atomic.Value
			cancelWatcher := func(cause error) { watcherCancelled.Store(fmt.Sprint(cause)) }
			provider := &recordingProvider{Provider: providers.NewEndpointslices(), applied: make(chan []string, 64)}

			done := make(chan error, 1)
			go func() {
				done <- processor.watchEndpoint(svcCtx, "node-a", service, provider, cancelWatcher)
			}()

			// The initial List is one snapshot: its only evaluation is the
			// full pre-outage set, then the relist snapshot is evaluated once.
			want := strings.Join(tc.want, ",")
			initial := "10.0.0.1,10.0.0.2"
			if tc.name == "readiness moves between existing slices" {
				initial = "10.0.0.1"
			}
			seenInitial := false
			for !seenInitial || lists.Load() < 2 {
				select {
				case endpoints := <-provider.applied:
					got := strings.Join(endpoints, ",")
					if got == initial {
						seenInitial = true
					} else if seenInitial && got == want {
						goto applied
					}
				case err := <-done:
					t.Fatalf("watchEndpoint returned instead of relisting: %v (panic=%t)", err, utils.IsPanicError(err))
				case <-time.After(15 * time.Second):
					t.Fatalf("snapshot not applied (initial=%t, lists=%d)", seenInitial, lists.Load())
				}
			}
			for {
				select {
				case endpoints := <-provider.applied:
					if strings.Join(endpoints, ",") == want {
						goto applied
					}
				case err := <-done:
					t.Fatalf("watchEndpoint returned instead of relisting: %v (panic=%t)", err, utils.IsPanicError(err))
				case <-time.After(15 * time.Second):
					t.Fatal("relist snapshot was not applied to the provider")
				}
			}
		applied:
			if len(tc.want) != 0 {
				provider.mu.Lock()
				counts := append([]int(nil), provider.counts...)
				provider.mu.Unlock()
				for _, count := range counts {
					if count == 0 {
						t.Fatalf("reconcile evaluated an empty endpoint set during the relist: counts %v", counts)
					}
				}
			}
			if cause := watcherCancelled.Load(); cause != nil {
				t.Fatalf("shared watcher cancelled: %v", cause)
			}
			if svcCtx.Ctx.Err() != nil {
				t.Fatal("relist cancelled the Service context")
			}

			svcCtx.Cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("watchEndpoint() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("watchEndpoint did not stop")
			}
		})
	}
}

// startDebouncedEndpointWatch runs watchEndpoint with the debouncer enabled
// against handler and returns the recording provider and a stop function.
func startDebouncedEndpointWatch(t *testing.T, debounce string, handler http.HandlerFunc) (*recordingProvider, func()) {
	t.Helper()
	clientSet := newTestClientSet(t, handler)
	processor, err := NewServicesProcessor(&kubevip.Config{DebounceTime: debounce}, nil, clientSet, clientSet,
		nil, nil, nil, nil, lease.NewManager(), nil)
	if err != nil {
		t.Fatalf("NewServicesProcessor() error = %v", err)
	}
	service := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc-a", Namespace: "default", UID: "uid-a"},
		Spec: v1.ServiceSpec{ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster}}
	svcCtx := servicecontext.New(t.Context())
	provider := &recordingProvider{Provider: providers.NewEndpointslices(), applied: make(chan []string, 64)}
	done := make(chan error, 1)
	go func() {
		done <- processor.watchEndpoint(svcCtx, "node-a", service, provider, func(cause error) {
			t.Errorf("shared watcher cancelled: %v", cause)
		})
	}()
	return provider, func() {
		svcCtx.Cancel()
		go func() {
			for range provider.applied {
			}
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("watchEndpoint() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("watchEndpoint did not stop")
		}
	}
}

func waitForEndpoints(t *testing.T, provider *recordingProvider, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case endpoints := <-provider.applied:
			if strings.Join(endpoints, ",") == want {
				return
			}
		case <-deadline:
			t.Fatalf("endpoint set %q was never evaluated", want)
		}
	}
}

func endpointSliceListJSON(rv string, items ...string) string {
	return fmt.Sprintf(`{"kind":"EndpointSliceList","apiVersion":"discovery.k8s.io/v1","metadata":{"resourceVersion":%q},"items":[%s]}`,
		rv, strings.Join(items, ","))
}

// TestEndpointsWatcherSnapshotSupersedesDebouncedEvents: an event still held
// by the debouncer when the watch fails must be delivered before the relist
// snapshot, never after it (it would overwrite the newer state).
// The 1h debounce time keeps the event pending until the relist: only the
// barrier can deliver it, so the order of the evaluated sets is deterministic.
func TestEndpointsWatcherSnapshotSupersedesDebouncedEvents(t *testing.T) {
	var lists atomic.Int32
	provider, stop := startDebouncedEndpointWatch(t, "1h", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("watch") != "true" {
			w.Header().Set("Content-Type", "application/json")
			if lists.Add(1) == 1 {
				_, _ = fmt.Fprint(w, endpointSliceListJSON("4",
					endpointSliceReadyJSON("slice-a", "3", "10.0.0.1", true), endpointSliceReadyJSON("slice-b", "4", "10.0.0.2", true)))
				return
			}
			_, _ = fmt.Fprint(w, endpointSliceListJSON("100",
				endpointSliceReadyJSON("slice-a", "8", "10.0.0.1", false), endpointSliceReadyJSON("slice-b", "9", "10.0.0.2", true)))
			return
		}
		switch query.Get("resourceVersion") {
		case "4":
			// slice-b goes unready (held by the debouncer), then the watch ends.
			writeWatchEvents(w,
				fmt.Sprintf(`{"type":"MODIFIED","object":%s}`, endpointSliceReadyJSON("slice-b", "5", "10.0.0.2", false)),
				fmt.Sprintf(`{"type":"ERROR","object":%s}`, statusJSON(http.StatusGone, metav1.StatusReasonGone)))
		default:
			<-r.Context().Done()
		}
	})
	defer stop()

	// The held event (slice-b unready) must be evaluated before the snapshot.
	want := []string{"10.0.0.1,10.0.0.2", "10.0.0.1", "10.0.0.2"}
	var got []string
	timeout := time.After(30 * time.Second)
	for len(got) < len(want) {
		select {
		case endpoints := <-provider.applied:
			if set := strings.Join(endpoints, ","); len(got) == 0 || got[len(got)-1] != set {
				got = append(got, set)
			}
		case <-timeout:
			t.Fatalf("evaluated endpoint sets %q, want %q", got, want)
		}
		if got[len(got)-1] != want[len(got)-1] {
			t.Fatalf("evaluated endpoint sets %q, want %q: debounced event was not delivered before the relist snapshot", got, want)
		}
	}
}

// TestEndpointsWatcherDeliversDeleteForListedObject: a Deleted event for an
// object that arrived through a List snapshot (so the debouncer never saw it)
// must still reach the provider.
func TestEndpointsWatcherDeliversDeleteForListedObject(t *testing.T) {
	provider, stop := startDebouncedEndpointWatch(t, "1s", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("watch") != "true" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, endpointSliceListJSON("4",
				endpointSliceJSON("slice-a", "3", "10.0.0.1"), endpointSliceJSON("slice-b", "4", "10.0.0.2")))
			return
		}
		if query.Get("resourceVersion") == "4" {
			writeWatchEvents(w, fmt.Sprintf(`{"type":"DELETED","object":%s}`, endpointSliceJSON("slice-b", "5", "10.0.0.2")))
		}
		<-r.Context().Done()
	})
	defer stop()

	waitForEndpoints(t, provider, "10.0.0.1,10.0.0.2", 5*time.Second)
	waitForEndpoints(t, provider, "10.0.0.1", 5*time.Second)
}
