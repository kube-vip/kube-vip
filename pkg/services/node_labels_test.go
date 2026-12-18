package services

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/instance"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/node/labeler"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const testServiceLabelPrefix = kubevip.ServiceProvided + "/"

// nodeLabelTestAPI serves node "node-a" with labels, the Services of the
// "default" namespace as a list, and Leases by name. Any other request,
// including a per-Service GET, fails the test.
type nodeLabelTestAPI struct {
	labels   map[string]string
	services []*v1.Service
	leases   map[string]string // "<namespace>/<name>" to holder
	failList bool
	onList   func()
	onPatch  func()

	mu        sync.Mutex
	patches   [][]string
	additions []map[string]string
}

func (api *nodeLabelTestAPI) serve(t *testing.T) *kubernetes.Clientset {
	t.Helper()
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: api.labels}}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		var body any
		leaseKey, isLease := strings.CutPrefix(request.URL.Path, "/apis/coordination.k8s.io/v1/namespaces/")
		switch {
		case request.URL.Path == "/api/v1/nodes/node-a" && request.Method == http.MethodPatch:
			added, removed := nodeLabelPatch(t, request)
			if api.onPatch != nil {
				api.onPatch()
			}
			api.mu.Lock()
			if len(removed) > 0 {
				api.patches = append(api.patches, removed)
			}
			if len(added) > 0 {
				api.additions = append(api.additions, added)
			}
			api.mu.Unlock()
			body = node
		case request.URL.Path == "/api/v1/nodes/node-a":
			body = node
		case request.URL.Path == "/api/v1/namespaces/default/services" && api.failList:
			writer.WriteHeader(http.StatusInternalServerError)
			body = &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonInternalError, Code: http.StatusInternalServerError}
		case request.URL.Path == "/api/v1/namespaces/default/services":
			if api.onList != nil {
				api.onList()
			}
			list := &v1.ServiceList{}
			for _, service := range api.services {
				list.Items = append(list.Items, *service)
			}
			body = list
		case isLease:
			key := strings.Replace(leaseKey, "/leases/", "/", 1)
			holder, found := api.leases[key]
			if !found {
				writer.WriteHeader(http.StatusNotFound)
				body = &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
					Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound}
				break
			}
			namespace, name, _ := strings.Cut(key, "/")
			body = &coordinationv1.Lease{
				TypeMeta:   metav1.TypeMeta{Kind: "Lease", APIVersion: "coordination.k8s.io/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder},
			}
		default:
			t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := json.NewEncoder(writer).Encode(body); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	clientSet, err := kubernetes.NewForConfig(&rest.Config{
		Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"},
	})
	if err != nil {
		t.Fatalf("create Kubernetes client: %v", err)
	}
	return clientSet
}

func (api *nodeLabelTestAPI) removalPatches() [][]string {
	api.mu.Lock()
	defer api.mu.Unlock()
	patches := make([][]string, 0, len(api.patches))
	for _, patch := range api.patches {
		patch = slices.Clone(patch)
		slices.Sort(patch)
		patches = append(patches, patch)
	}
	return patches
}

func (api *nodeLabelTestAPI) labelAdditions() []map[string]string {
	api.mu.Lock()
	defer api.mu.Unlock()
	return slices.Clone(api.additions)
}

// newNodeLabelTestProcessor returns a processor for the Services of the
// "default" namespace with load balancer class "kube-vip", served by api.
func newNodeLabelTestProcessor(t *testing.T, api *nodeLabelTestAPI) (*Processor, *labeler.Manager) {
	t.Helper()
	clientSet := api.serve(t)
	labelManager := labeler.NewManager("node-a", clientSet)
	return &Processor{
		config: &kubevip.Config{
			NodeName: "node-a", EnableNodeLabeling: true, EnableServices: true, ServiceNamespace: "default",
			LoadBalancerClassName: "kube-vip",
		},
		lbClassFilter:    lbClassFilter,
		serviceLock:      newTestServiceLocks(),
		clientSet:        clientSet,
		nodeLabelManager: labelManager,
	}, labelManager
}

func testLoadBalancer(name, class string) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name)},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, LoadBalancerClass: &class},
	}
}

func TestRemoveStaleNodeLabels(t *testing.T) {
	active := testLoadBalancer("active", "kube-vip")
	demoted := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "demoted", Namespace: "default", UID: "demoted"},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeClusterIP},
	}
	services := []*v1.Service{
		active, testLoadBalancer("stopped", "kube-vip"), testLoadBalancer("follower", "kube-vip"),
		testLoadBalancer("foreign", "other"), demoted,
	}
	labels := map[string]string{
		testServiceLabelPrefix + "active.default":        "192.0.2.1",
		testServiceLabelPrefix + "stopped.default":       "192.0.2.2",
		testServiceLabelPrefix + "follower.default":      "192.0.2.3",
		testServiceLabelPrefix + "deleted.default":       "192.0.2.4",
		testServiceLabelPrefix + "demoted.default":       "192.0.2.5",
		testServiceLabelPrefix + "foreign.default":       "192.0.2.6",
		testServiceLabelPrefix + "elsewhere.kube-system": "192.0.2.7",
		kubevip.HasIP: "192.0.2.8",
	}
	wantRemoved := [][]string{{
		testServiceLabelPrefix + "deleted.default",
		testServiceLabelPrefix + "demoted.default",
		testServiceLabelPrefix + "follower.default",
		testServiceLabelPrefix + "stopped.default",
	}}
	api := &nodeLabelTestAPI{labels: labels, services: services}
	processor, labelManager := newNodeLabelTestProcessor(t, api)
	claimTestNodeLabels(t, processor, active.UID, generateLabelsFromService(active))

	if err := processor.RemoveStaleNodeLabels(context.Background(), labelManager); err != nil {
		t.Fatalf("RemoveStaleNodeLabels() error = %v", err)
	}
	if got := api.removalPatches(); !slices.EqualFunc(got, wantRemoved, slices.Equal[[]string]) {
		t.Fatalf("removal patches = %v, want %v", got, wantRemoved)
	}
}

func TestRecoverNodeLabels(t *testing.T) {
	api := &nodeLabelTestAPI{
		labels: map[string]string{
			testServiceLabelPrefix + "mine.default":        "192.0.2.1",
			testServiceLabelPrefix + "theirs.default":      "192.0.2.2",
			testServiceLabelPrefix + "deleted.default":     "192.0.2.3",
			testServiceLabelPrefix + "foreign.default":     "192.0.2.4",
			testServiceLabelPrefix + "outside.kube-system": "192.0.2.5",
			kubevip.HasIP:            "192.0.2.6",
			"kubernetes.io/hostname": "node-a",
		},
		services: []*v1.Service{
			testLoadBalancer("mine", "kube-vip"), testLoadBalancer("theirs", "kube-vip"),
			testLoadBalancer("foreign", "other"),
		},
		leases: map[string]string{
			"default/kubevip-mine":      "node-a",
			"default/kubevip-theirs":    "node-b",
			"kube-system/plndr-cp-lock": "node-b",
		},
	}
	processor, labelManager := newNodeLabelTestProcessor(t, api)
	processor.config.EnableServices = true
	processor.config.EnableServicesElection = true
	processor.config.EnableControlPlane = true
	processor.config.EnableLeaderElection = true
	processor.config.LeaseName = "kube-system/plndr-cp-lock"

	if err := processor.RecoverNodeLabels(context.Background(), labelManager); err != nil {
		t.Fatalf("RecoverNodeLabels() error = %v", err)
	}
	want := [][]string{{
		kubevip.HasIP,
		testServiceLabelPrefix + "deleted.default",
		testServiceLabelPrefix + "theirs.default",
	}}
	if got := api.removalPatches(); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("removal patches = %v, want %v", got, want)
	}
}

func TestRecoverNodeLabelsChecksControlPlaneLabelWhenServiceListFails(t *testing.T) {
	api := &nodeLabelTestAPI{
		labels: map[string]string{
			testServiceLabelPrefix + "deleted.default": "192.0.2.1",
			kubevip.HasIP: "192.0.2.2",
		},
		leases:   map[string]string{"kube-system/plndr-cp-lock": "node-b"},
		failList: true,
	}
	processor, labelManager := newNodeLabelTestProcessor(t, api)
	processor.config.EnableControlPlane = true
	processor.config.EnableLeaderElection = true
	processor.config.LeaseName = "kube-system/plndr-cp-lock"

	if err := processor.RecoverNodeLabels(context.Background(), labelManager); err == nil {
		t.Fatal("RecoverNodeLabels() error = nil, want the Service list error")
	}
	want := [][]string{{kubevip.HasIP}}
	if got := api.removalPatches(); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("removal patches = %v, want %v", got, want)
	}
}

func TestRemoveStaleControlPlaneNodeLabel(t *testing.T) {
	hasIP := map[string]string{kubevip.HasIP: "192.0.2.1"}
	for _, tc := range []struct {
		name    string
		leading bool
		want    [][]string
	}{
		{name: "label is removed while the control plane does not lead", want: [][]string{{kubevip.HasIP}}},
		{name: "label is kept while the control plane leads", leading: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &nodeLabelTestAPI{labels: map[string]string{
				kubevip.HasIP: "192.0.2.1",
				testServiceLabelPrefix + "deleted.default": "192.0.2.2",
			}}
			processor, labelManager := newNodeLabelTestProcessor(t, api)
			processor.config.EnableServices = false
			processor.config.EnableControlPlane = true
			api.onList = func() { t.Error("listed Services although this instance does not provide them") }
			if tc.leading {
				if err := processor.ControlPlaneNodeLabeler().AddLabel(hasIP); err != nil {
					t.Fatalf("AddLabel() error = %v", err)
				}
			}

			if err := processor.RemoveStaleNodeLabels(context.Background(), labelManager); err != nil {
				t.Fatalf("RemoveStaleNodeLabels() error = %v", err)
			}
			if got := api.removalPatches(); !slices.EqualFunc(got, tc.want, slices.Equal[[]string]) {
				t.Fatalf("removal patches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReconcileRestoresControlPlaneNodeLabel(t *testing.T) {
	hasIP := map[string]string{kubevip.HasIP: "192.0.2.1"}
	newLeadingProcessor := func(t *testing.T, api *nodeLabelTestAPI) (*Processor, *labeler.Manager) {
		t.Helper()
		processor, labelManager := newNodeLabelTestProcessor(t, api)
		processor.config.EnableServices = false
		processor.config.EnableControlPlane = true
		claimTestNodeLabels(t, processor, controlPlaneLabelOwner, hasIP)
		return processor, labelManager
	}

	t.Run("missing label of the leading control plane is added", func(t *testing.T) {
		api := &nodeLabelTestAPI{labels: map[string]string{}}
		processor, labelManager := newLeadingProcessor(t, api)

		if err := processor.reconcileNodeLabels(context.Background(), labelManager); err != nil {
			t.Fatalf("reconcileNodeLabels() error = %v", err)
		}
		want := []map[string]string{hasIP}
		if got := api.labelAdditions(); !slices.EqualFunc(got, want, maps.Equal[map[string]string, map[string]string]) {
			t.Fatalf("label additions = %v, want %v", got, want)
		}
	})

	t.Run("label released during its restore is removed afterwards", func(t *testing.T) {
		api := &nodeLabelTestAPI{labels: map[string]string{}}
		processor, labelManager := newLeadingProcessor(t, api)
		restoring := make(chan struct{})
		release := make(chan struct{})
		var restoringOnce, releaseOnce sync.Once
		// Registered after the server, so it runs before the server waits for
		// the blocked patch handler.
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		api.onPatch = func() {
			restoringOnce.Do(func() { close(restoring) })
			<-release
		}

		reconciled := make(chan error, 1)
		go func() { reconciled <- processor.reconcileNodeLabels(context.Background(), labelManager) }()
		select {
		case <-restoring:
		case <-time.After(time.Second):
			t.Fatal("reconcile did not restore the missing label")
		}

		removed := make(chan error, 1)
		go func() { removed <- processor.ControlPlaneNodeLabeler().RemoveLabel(hasIP) }()
		select {
		case err := <-removed:
			t.Fatalf("control plane removed its label before the restore completed, err = %v", err)
		case <-time.After(50 * time.Millisecond):
		}

		releaseOnce.Do(func() { close(release) })
		if err := <-removed; err != nil {
			t.Fatalf("RemoveLabel() error = %v", err)
		}
		if err := <-reconciled; err != nil {
			t.Fatalf("reconcileNodeLabels() error = %v", err)
		}
		want := [][]string{{kubevip.HasIP}}
		if got := api.removalPatches(); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Fatalf("removal patches = %v, want %v", got, want)
		}
	})
}

// nodeLabelPatch decodes a node label merge patch and returns the labels it
// adds and the keys it removes.
func nodeLabelPatch(t *testing.T, request *http.Request) (map[string]string, []string) {
	t.Helper()
	var patch struct {
		Metadata struct {
			Labels map[string]*string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(request.Body).Decode(&patch); err != nil {
		t.Errorf("decode node patch: %v", err)
	}
	added := map[string]string{}
	var removed []string
	for key, value := range patch.Metadata.Labels {
		if value == nil {
			removed = append(removed, key)
			continue
		}
		added[key] = *value
	}
	return added, removed
}

func TestStaleNodeLabelSweepRespectsClaims(t *testing.T) {
	activating := testLoadBalancer("activating", "kube-vip")
	newAPI := func() *nodeLabelTestAPI {
		return &nodeLabelTestAPI{labels: map[string]string{
			testServiceLabelPrefix + "activating.default": "192.0.2.1",
			testServiceLabelPrefix + "deleted.default":    "192.0.2.2",
		}, services: []*v1.Service{activating}}
	}

	t.Run("label claimed after the stale check is kept", func(t *testing.T) {
		api := newAPI()
		processor, labelManager := newNodeLabelTestProcessor(t, api)
		api.onList = func() {
			claimTestNodeLabels(t, processor, activating.UID, generateLabelsFromService(activating))
		}

		if err := processor.RemoveStaleNodeLabels(context.Background(), labelManager); err != nil {
			t.Fatalf("RemoveStaleNodeLabels() error = %v", err)
		}
		want := [][]string{{testServiceLabelPrefix + "deleted.default"}}
		if got := api.removalPatches(); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Fatalf("removal patches = %v, want %v", got, want)
		}
	})

	t.Run("claim waits for an in-flight removal", func(t *testing.T) {
		api := newAPI()
		processor, labelManager := newNodeLabelTestProcessor(t, api)
		patching := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		// Registered after the server, so it runs before the server waits for
		// the blocked patch handler.
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		api.onPatch = func() {
			close(patching)
			<-release
		}

		swept := make(chan error, 1)
		go func() { swept <- processor.RemoveStaleNodeLabels(context.Background(), labelManager) }()
		select {
		case <-patching:
		case <-time.After(time.Second):
			t.Fatal("stale label sweep did not send its removal patch")
		}

		claimed := make(chan struct{})
		go func() {
			claimTestNodeLabels(t, processor, activating.UID, generateLabelsFromService(activating))
			close(claimed)
		}()
		select {
		case <-claimed:
			t.Fatal("label claim did not wait for the in-flight removal patch")
		case <-time.After(50 * time.Millisecond):
		}

		releaseOnce.Do(func() { close(release) })
		select {
		case <-claimed:
		case <-time.After(time.Second):
			t.Fatal("label claim stayed blocked after the removal patch completed")
		}
		if err := <-swept; err != nil {
			t.Fatalf("RemoveStaleNodeLabels() error = %v", err)
		}
	})
}

func nodeLabelClaimed(p *Processor, uid types.UID) bool {
	p.nodeLabelMu.Lock()
	defer p.nodeLabelMu.Unlock()
	_, claimed := p.nodeLabelClaims[uid]
	return claimed
}

// claimTestNodeLabels claims labels for owner as if its AddLabel patch was
// already done.
func claimTestNodeLabels(t *testing.T, p *Processor, owner types.UID, labels map[string]string) {
	t.Helper()
	added, err := p.claimNodeLabels(context.Background(), owner, labels)
	if err != nil {
		t.Errorf("claimNodeLabels() error = %v", err)
		return
	}
	added()
}

func TestNodeLabelClaimFollowsServiceLifecycle(t *testing.T) {
	addClaimedService := func(t *testing.T) (*Processor, *v1.Service) {
		t.Helper()
		service := admissionTestService("claimed", "192.0.2.10")
		processor := &Processor{
			serviceLock:      newTestServiceLocks(),
			config:           &kubevip.Config{DisableServiceUpdates: true, EnableServicesElection: true},
			ServiceInstances: []*instance.Instance{{ServiceUID: service.UID, ServiceSnapshot: service}},
			nodeLabelManager: &testLabeler{},
		}
		initializeTestElectionCoordinators(processor)
		svcCtx := publishTestServiceContext(processor, service)
		if err := processor.addService(context.Background(), svcCtx, service, &sync.WaitGroup{}); err != nil {
			t.Fatalf("addService() error = %v", err)
		}
		if !nodeLabelClaimed(processor, service.UID) {
			t.Fatal("configured Service did not claim its node label")
		}
		return processor, service
	}

	t.Run("deletion releases the claim", func(t *testing.T) {
		processor, service := addClaimedService(t)
		if err := processor.deleteService(context.Background(), service.UID, nil); err != nil {
			t.Fatalf("deleteService() error = %v", err)
		}
		if nodeLabelClaimed(processor, service.UID) {
			t.Fatal("deleted Service kept its node label claim")
		}
	})

	t.Run("stopping Services releases the claim", func(t *testing.T) {
		processor, service := addClaimedService(t)
		processor.Stop()
		if nodeLabelClaimed(processor, service.UID) {
			t.Fatal("stopped Service kept its node label claim")
		}
	})
}
