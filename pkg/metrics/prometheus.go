package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	serviceElectionLoopsMu   sync.Mutex
	serviceElectionLoopCount = map[string]int{}
	vipAddressesMu           sync.Mutex
	vipAddressReferences     = map[string]int{}
	vipAddressLabelCounts    = map[string]int{}
	egressRulesRefreshersMu  sync.RWMutex
	egressRulesRefreshers    []func()
)

var (
	// Service / VIP Lifecycle
	ActiveServices = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_active_services", Help: "How many LB services are currently managed"},
		[]string{"namespace"},
	)
	ServiceReconcileErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_service_reconcile_errors_total", Help: "Count reconcile failures"},
		[]string{"namespace", "name", "reason"},
	)
	ServiceReconcileDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{Name: "kube_vip_service_reconcile_duration_seconds", Help: "How long AddOrModify takes end-to-end"},
		[]string{"namespace"},
	)
	VIPAddresses = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_vip_addresses", Help: "VIP addresses currently held by interface and address family"},
		[]string{"interface", "family"},
	)
	VIPOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_vip_operations_total", Help: "VIP address operations by operation and result"},
		[]string{"op", "result"},
	)
	ARPAdvertisementsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_arp_advertisements_total", Help: "Gratuitous ARP advertisements by result"},
		[]string{"result"},
	)
	NDPAdvertisementsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_ndp_advertisements_total", Help: "Gratuitous NDP advertisements by result"},
		[]string{"result"},
	)
	RouteOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_route_operations_total", Help: "Routing table operations by operation and result"},
		[]string{"op", "result"},
	)
	DNSResolutionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_dns_resolutions_total", Help: "DNS resolutions by result"},
		[]string{"result"},
	)
	DNSIPChangesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{Name: "kube_vip_dns_ip_changes_total", Help: "DNS-driven VIP IP changes"},
	)
	BGPRoutesAdvertised = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_bgp_routes_advertised", Help: "BGP routes currently advertised by address family"},
		[]string{"family"},
	)
	BGPRouteOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_bgp_route_operations_total", Help: "BGP route operations by operation and result"},
		[]string{"op", "result"},
	)
	EgressRules = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_egress_rules", Help: "Egress SNAT rules currently configured by table"},
		[]string{"table"},
	)
	EgressOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_egress_operations_total", Help: "Egress SNAT operations by operation and result"},
		[]string{"op", "result"},
	)

	// This is a prometheus counter used to count the number of events received
	// from the service watcher
	CountServiceWatchEvent = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "kube_vip",
		Subsystem: "manager",
		Name:      "all_services_events",
		Help:      "Count all events fired by the service watcher categorised by event type",
	}, []string{"type"})

	// Leader Election
	LeaderTransitionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_leader_election_transitions_total", Help: "Frequent transitions mean instability"},
		[]string{"lease_name"},
	)
	IsLeader = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_is_leader", Help: "1 if this node currently holds the lease"},
		[]string{"node", "lease_name"},
	)
	WatcherLoops = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_watcher_loops", Help: "Live watcher loops by kind"},
		[]string{"kind"},
	)
	ElectionLoops = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_election_loops", Help: "Live leader election loops by type"},
		[]string{"type"},
	)
	ServiceElectionLoops = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_service_election_loops",
			Help: "Live per-service leader election restart loops on this node; more than 1 per service means loops leaked"},
		[]string{"namespace", "name"},
	)
	ServiceElectionAttemptsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_service_election_attempts_total",
			Help: "Election attempts made by the per-service leader election restart loop"},
		[]string{"namespace", "name"},
	)
	ServiceElectionErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_service_election_errors_total",
			Help: "Per-service leader election failures by reason"},
		[]string{"namespace", "name", "reason"},
	)
	WatcherFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_vip_watcher_failures_total", Help: "Watcher failures by kind and reason"},
		[]string{"kind", "reason"},
	)

	// This is a prometheus gauge indicating the state of the sessions.
	// 1 means "ESTABLISHED", 0 means "NOT ESTABLISHED"
	BGPSessionInfoGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "kube_vip",
		Subsystem: "manager",
		Name:      "bgp_session_info",
		Help:      "Display state of session by setting metric for label value with current state to 1",
	}, []string{"state", "peer"},
	)
	UPNPMappings = prometheus.NewGauge(
		prometheus.GaugeOpts{Name: "kube_vip_upnp_mappings", Help: "UPNP mappings currently tracked"},
	)

	// General Health
	BuildInfo = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "kube_vip_build_info", Help: "Constant 1; track version skew across nodes"},
		[]string{"version", "build", "node"},
	)
)

var registerOnce sync.Once

// RegisterPrometheusMetrics registers all kube-vip metrics with the default
// Prometheus registry.
func RegisterPrometheusMetrics() {
	registerOnce.Do(func() {
		// Register all metrics with Prometheus
		prometheus.MustRegister(
			ActiveServices,
			ServiceReconcileErrorsTotal,
			ServiceReconcileDuration,
			VIPAddresses,
			VIPOperationsTotal,
			ARPAdvertisementsTotal,
			NDPAdvertisementsTotal,
			RouteOperationsTotal,
			DNSResolutionsTotal,
			DNSIPChangesTotal,
			BGPRoutesAdvertised,
			BGPRouteOperationsTotal,
			egressRulesCollector{gauge: EgressRules},
			EgressOperationsTotal,
			LeaderTransitionsTotal,
			IsLeader,
			WatcherLoops,
			ElectionLoops,
			ServiceElectionLoops,
			ServiceElectionAttemptsTotal,
			ServiceElectionErrorsTotal,
			WatcherFailuresTotal,
			BGPSessionInfoGauge,
			UPNPMappings,
			BuildInfo,
			CountServiceWatchEvent,
		)
	})
}

// egressRulesCollector refreshes the egress rule counts before a scrape
// collects them, so SNAT mutations never have to scan the whole ruleset.
type egressRulesCollector struct {
	gauge *prometheus.GaugeVec
}

func (c egressRulesCollector) Describe(ch chan<- *prometheus.Desc) {
	c.gauge.Describe(ch)
}

func (c egressRulesCollector) Collect(ch chan<- prometheus.Metric) {
	egressRulesRefreshersMu.RLock()
	refreshers := make([]func(), len(egressRulesRefreshers))
	copy(refreshers, egressRulesRefreshers)
	egressRulesRefreshersMu.RUnlock()

	for _, refresh := range refreshers {
		refresh()
	}
	c.gauge.Collect(ch)
}

// RegisterEgressRulesRefresher registers a callback that recounts
// kube_vip_egress_rules before the gauge is collected. Callbacks must only
// publish counts; the collector reads the gauge afterwards.
func RegisterEgressRulesRefresher(refresh func()) {
	if refresh == nil {
		return
	}
	egressRulesRefreshersMu.Lock()
	defer egressRulesRefreshersMu.Unlock()
	egressRulesRefreshers = append(egressRulesRefreshers, refresh)
}

// SetEgressRules updates a table snapshot and removes an empty dynamic series.
func SetEgressRules(table string, count int) {
	if count == 0 {
		EgressRules.DeleteLabelValues(table)
		return
	}
	EgressRules.WithLabelValues(table).Set(float64(count))
}

// TrackVIPAddress adds a reference to an address and increments the aggregate
// gauge only when that address gains its first owner in this process.
func TrackVIPAddress(iface, family, address string) {
	addressKey := iface + "\x00" + family + "\x00" + address
	labelKey := iface + "\x00" + family

	vipAddressesMu.Lock()
	defer vipAddressesMu.Unlock()

	if vipAddressReferences[addressKey] == 0 {
		vipAddressLabelCounts[labelKey]++
		VIPAddresses.WithLabelValues(iface, family).Inc()
	}
	vipAddressReferences[addressKey]++
}

// UntrackVIPAddress removes an address reference and deletes the aggregate
// series when no tracked addresses remain for its interface and family.
func UntrackVIPAddress(iface, family, address string) {
	addressKey := iface + "\x00" + family + "\x00" + address
	labelKey := iface + "\x00" + family

	vipAddressesMu.Lock()
	defer vipAddressesMu.Unlock()

	references := vipAddressReferences[addressKey]
	if references == 0 {
		return
	}
	if references > 1 {
		vipAddressReferences[addressKey] = references - 1
		return
	}

	delete(vipAddressReferences, addressKey)
	remaining := vipAddressLabelCounts[labelKey] - 1
	if remaining == 0 {
		delete(vipAddressLabelCounts, labelKey)
		VIPAddresses.DeleteLabelValues(iface, family)
		return
	}
	vipAddressLabelCounts[labelKey] = remaining
	VIPAddresses.WithLabelValues(iface, family).Dec()
}

// TrackServiceElectionLoop increments the loop gauge and returns a function
// that decrements it and removes the series after the final loop exits.
func TrackServiceElectionLoop(namespace, name string) func() {
	key := namespace + "\x00" + name
	serviceElectionLoopsMu.Lock()
	serviceElectionLoopCount[key]++
	ServiceElectionLoops.WithLabelValues(namespace, name).Inc()
	serviceElectionLoopsMu.Unlock()

	return func() {
		serviceElectionLoopsMu.Lock()
		defer serviceElectionLoopsMu.Unlock()

		count := serviceElectionLoopCount[key]
		if count <= 1 {
			delete(serviceElectionLoopCount, key)
			ServiceElectionLoops.DeleteLabelValues(namespace, name)
			return
		}
		serviceElectionLoopCount[key] = count - 1
		ServiceElectionLoops.WithLabelValues(namespace, name).Dec()
	}
}

// TrackElectionLoop records a live leader election runner.
func TrackElectionLoop(kind string) func() {
	ElectionLoops.WithLabelValues(kind).Inc()
	return func() { ElectionLoops.WithLabelValues(kind).Dec() }
}

// TrackWatcherLoop records a live watcher runner.
func TrackWatcherLoop(kind string) func() {
	WatcherLoops.WithLabelValues(kind).Inc()
	return func() { WatcherLoops.WithLabelValues(kind).Dec() }
}
