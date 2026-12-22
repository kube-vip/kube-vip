package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestBuildInfoScrape(t *testing.T) {
	BuildInfo.Reset()
	t.Cleanup(BuildInfo.Reset)

	BuildInfo.WithLabelValues("v1.2.3", "abc123", "node-a").Set(1)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(BuildInfo)

	request := httptest.NewRequest("GET", "/metrics", nil)
	response := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("scrape status = %d, want 200", response.Code)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading scrape: %v", err)
	}
	if err := testutil.GatherAndCompare(registry, strings.NewReader(`# HELP kube_vip_build_info Constant 1; track version skew across nodes
# TYPE kube_vip_build_info gauge
kube_vip_build_info{build="abc123",node="node-a",version="v1.2.3"} 1
`), "kube_vip_build_info"); err != nil {
		t.Fatalf("scraping build info: %v", err)
	}
	if !strings.Contains(string(body), `kube_vip_build_info{build="abc123",node="node-a",version="v1.2.3"} 1`) {
		t.Fatalf("scrape does not contain build info: %s", body)
	}
}

func TestTrackServiceElectionLoopDeletesOnlyAfterFinalExit(t *testing.T) {
	ServiceElectionLoops.Reset()
	t.Cleanup(ServiceElectionLoops.Reset)

	doneFirst := TrackServiceElectionLoop("default", "api")
	doneSecond := TrackServiceElectionLoop("default", "api")
	if got := testutil.ToFloat64(ServiceElectionLoops.WithLabelValues("default", "api")); got != 2 {
		t.Fatalf("loop gauge = %v, want 2", got)
	}

	doneFirst()
	if got := testutil.ToFloat64(ServiceElectionLoops.WithLabelValues("default", "api")); got != 1 {
		t.Fatalf("loop gauge after first exit = %v, want 1", got)
	}
	doneSecond()

	registry := prometheus.NewRegistry()
	registry.MustRegister(ServiceElectionLoops)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering loop gauge: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("loop series remains after final exit: %v", families)
	}
}

func TestLoopMetricsRegisterAndTrackLiveness(t *testing.T) {
	WatcherLoops.Reset()
	ElectionLoops.Reset()
	t.Cleanup(func() {
		WatcherLoops.Reset()
		ElectionLoops.Reset()
	})

	registry := prometheus.NewRegistry()
	registry.MustRegister(WatcherLoops, ElectionLoops)

	watcher := WatcherLoops.WithLabelValues("service")
	election := ElectionLoops.WithLabelValues("kubernetes")

	watcher.Inc()
	election.Inc()
	if got := testutil.ToFloat64(watcher); got != 1 {
		t.Fatalf("watcher loop gauge is %v, want 1", got)
	}
	if got := testutil.ToFloat64(election); got != 1 {
		t.Fatalf("election loop gauge is %v, want 1", got)
	}

	watcher.Dec()
	election.Dec()
	if got := testutil.ToFloat64(watcher); got != 0 {
		t.Fatalf("watcher loop gauge is %v after stop, want 0", got)
	}
	if got := testutil.ToFloat64(election); got != 0 {
		t.Fatalf("election loop gauge is %v after stop, want 0", got)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering loop gauges: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, family := range families {
		seen[family.GetName()] = true
	}
	for _, name := range []string{"kube_vip_watcher_loops", "kube_vip_election_loops"} {
		if !seen[name] {
			t.Errorf("loop gauge %q was not registered", name)
		}
	}
}

func TestDataplaneMetricsRegister(t *testing.T) {
	VIPAddresses.Reset()
	VIPOperationsTotal.Reset()
	ARPAdvertisementsTotal.Reset()
	NDPAdvertisementsTotal.Reset()
	RouteOperationsTotal.Reset()
	DNSResolutionsTotal.Reset()
	t.Cleanup(func() {
		VIPAddresses.Reset()
		VIPOperationsTotal.Reset()
		ARPAdvertisementsTotal.Reset()
		NDPAdvertisementsTotal.Reset()
		RouteOperationsTotal.Reset()
		DNSResolutionsTotal.Reset()
	})

	registry := prometheus.NewRegistry()
	registry.MustRegister(
		VIPAddresses,
		VIPOperationsTotal,
		ARPAdvertisementsTotal,
		NDPAdvertisementsTotal,
		RouteOperationsTotal,
		DNSResolutionsTotal,
		DNSIPChangesTotal,
	)

	VIPAddresses.WithLabelValues("eth0", "IPv4").Inc()
	VIPOperationsTotal.WithLabelValues("add", "ok").Inc()
	ARPAdvertisementsTotal.WithLabelValues("ok").Inc()
	NDPAdvertisementsTotal.WithLabelValues("error").Inc()
	RouteOperationsTotal.WithLabelValues("replace", "ok").Inc()
	DNSResolutionsTotal.WithLabelValues("error").Inc()
	DNSIPChangesTotal.Inc()

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering dataplane metrics: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, family := range families {
		seen[family.GetName()] = true
	}
	for _, name := range []string{
		"kube_vip_vip_addresses",
		"kube_vip_vip_operations_total",
		"kube_vip_arp_advertisements_total",
		"kube_vip_ndp_advertisements_total",
		"kube_vip_route_operations_total",
		"kube_vip_dns_resolutions_total",
		"kube_vip_dns_ip_changes_total",
	} {
		if !seen[name] {
			t.Errorf("dataplane metric %q was not registered", name)
		}
	}
}

func TestPR14CMetricsRegisterAndTrack(t *testing.T) {
	BGPRoutesAdvertised.Reset()
	BGPRouteOperationsTotal.Reset()
	EgressRules.Reset()
	EgressOperationsTotal.Reset()
	WatcherFailuresTotal.Reset()
	BGPSessionInfoGauge.Reset()
	UPNPMappings.Set(0)
	t.Cleanup(func() {
		BGPRoutesAdvertised.Reset()
		BGPRouteOperationsTotal.Reset()
		EgressRules.Reset()
		EgressOperationsTotal.Reset()
		WatcherFailuresTotal.Reset()
		BGPSessionInfoGauge.Reset()
		UPNPMappings.Set(0)
	})

	registry := prometheus.NewRegistry()
	registry.MustRegister(
		BGPRoutesAdvertised,
		BGPRouteOperationsTotal,
		EgressRules,
		EgressOperationsTotal,
		WatcherFailuresTotal,
		BGPSessionInfoGauge,
		UPNPMappings,
	)

	BGPRoutesAdvertised.WithLabelValues("IPv4").Set(1)
	BGPRouteOperationsTotal.WithLabelValues("add", "ok").Inc()
	EgressRules.WithLabelValues("kube_vip_v4").Set(2)
	EgressOperationsTotal.WithLabelValues("delete", "error").Inc()
	WatcherFailuresTotal.WithLabelValues("service", "watch_error").Inc()
	BGPSessionInfoGauge.WithLabelValues("ESTABLISHED", "127.0.0.1:179").Set(1)
	UPNPMappings.Set(3)

	if got := testutil.ToFloat64(BGPRoutesAdvertised.WithLabelValues("IPv4")); got != 1 {
		t.Fatalf("BGP advertised route gauge is %v, want 1", got)
	}
	if got := testutil.ToFloat64(EgressRules.WithLabelValues("kube_vip_v4")); got != 2 {
		t.Fatalf("egress rule gauge is %v, want 2", got)
	}
	if got := testutil.ToFloat64(UPNPMappings); got != 3 {
		t.Fatalf("UPNP mapping gauge is %v, want 3", got)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering PR-14c metrics: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, family := range families {
		seen[family.GetName()] = true
	}
	for _, name := range []string{
		"kube_vip_bgp_routes_advertised",
		"kube_vip_bgp_route_operations_total",
		"kube_vip_egress_rules",
		"kube_vip_egress_operations_total",
		"kube_vip_watcher_failures_total",
		"kube_vip_manager_bgp_session_info",
		"kube_vip_upnp_mappings",
	} {
		if !seen[name] {
			t.Errorf("PR-14c metric %q was not registered", name)
		}
	}
}

func TestSetEgressRulesDeletesEmptyTableSeries(t *testing.T) {
	EgressRules.Reset()
	t.Cleanup(EgressRules.Reset)

	SetEgressRules("kube_vip_v4", 2)
	if got := testutil.ToFloat64(EgressRules.WithLabelValues("kube_vip_v4")); got != 2 {
		t.Fatalf("egress rules = %v, want 2", got)
	}
	SetEgressRules("kube_vip_v4", 0)

	registry := prometheus.NewRegistry()
	registry.MustRegister(EgressRules)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering egress rules: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("empty egress table series remains: %v", families)
	}
}

func TestEgressRulesRefresherRunsBeforeCollection(t *testing.T) {
	EgressRules.Reset()

	egressRulesRefreshersMu.Lock()
	previousRefreshers := egressRulesRefreshers
	egressRulesRefreshers = nil
	egressRulesRefreshersMu.Unlock()
	t.Cleanup(func() {
		EgressRules.Reset()
		egressRulesRefreshersMu.Lock()
		egressRulesRefreshers = previousRefreshers
		egressRulesRefreshersMu.Unlock()
	})

	calls := 0
	RegisterEgressRulesRefresher(func() {
		calls++
		SetEgressRules("kube_vip_v4", calls)
	})

	registry := prometheus.NewRegistry()
	registry.MustRegister(egressRulesCollector{gauge: EgressRules})
	scrape := func() []*dto.MetricFamily {
		t.Helper()
		families, err := registry.Gather()
		if err != nil {
			t.Fatalf("gathering egress rules: %v", err)
		}
		return families
	}

	families := scrape()
	if calls != 1 {
		t.Fatalf("refresher calls after first scrape = %d, want 1", calls)
	}
	if got := testutil.ToFloat64(EgressRules.WithLabelValues("kube_vip_v4")); got != 1 {
		t.Fatalf("egress rules after first scrape = %v, want 1", got)
	}
	if len(families) != 1 {
		t.Fatalf("scraped metric families = %d, want 1", len(families))
	}

	scrape()
	if calls != 2 {
		t.Fatalf("refresher calls after second scrape = %d, want 2", calls)
	}
	if got := testutil.ToFloat64(EgressRules.WithLabelValues("kube_vip_v4")); got != 2 {
		t.Fatalf("egress rules after second scrape = %v, want 2", got)
	}

	// A refresher that finds no rules removes the stale series for the scrape.
	RegisterEgressRulesRefresher(func() { SetEgressRules("kube_vip_v4", 0) })
	if families := scrape(); len(families) != 0 {
		t.Fatalf("empty egress table series remains after scrape: %v", families)
	}
}
