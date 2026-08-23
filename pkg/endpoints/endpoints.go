package endpoints

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"

	log "log/slog"

	"github.com/kube-vip/kube-vip/pkg/bgp"
	"github.com/kube-vip/kube-vip/pkg/endpoints/providers"
	"github.com/kube-vip/kube-vip/pkg/instance"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/route"
	"github.com/kube-vip/kube-vip/pkg/servicecontext"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/kube-vip/kube-vip/pkg/wireguard"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
)

type serviceInstanceFinder func(*v1.Service) *instance.Instance

type Processor struct {
	config              *kubevip.Config
	provider            providers.Provider
	bgpServer           *bgp.Server
	worker              endpointWorker
	findServiceInstance serviceInstanceFinder
	serviceLocks        ServiceLocker
}

type reconcileResult struct {
	updatedService        *v1.Service
	instance              *instance.Instance
	annotationsChanged    bool
	skip                  bool
	endpointCount         int
	readinessToInvalidate servicecontext.ReadinessGeneration
	invalidateReadiness   bool
}

// ServiceLocker serializes operations belonging to the same Service UID.
type ServiceLocker interface {
	Lock(types.UID)
	Unlock(types.UID) error
}

func NewEndpointProcessor(config *kubevip.Config, provider providers.Provider, bgpServer *bgp.Server,
	findServiceInstance serviceInstanceFinder, tunnelMgr wireguard.ServiceTunnelManager, routeMgr *route.Manager,
	serviceLocks ServiceLocker, clients ...kubernetes.Interface) *Processor {
	worker := newEndpointWorker(config, provider, bgpServer, tunnelMgr, routeMgr)
	if bgpWorker, ok := worker.(*BGP); ok && len(clients) > 0 {
		bgpWorker.client = clients[0]
	}
	return &Processor{
		config:              config,
		provider:            provider,
		bgpServer:           bgpServer,
		findServiceInstance: findServiceInstance,
		serviceLocks:        serviceLocks,
		worker:              worker,
	}
}

// Reconcile applies a watch event to the provider and reconciles the service
// against the endpoints that remain afterwards. A deleted object is only one of
// potentially several backing the service, so deletions are recomputed rather
// than assumed to empty it. It reports whether the caller should skip this event
// and wait for the next one.
func (p *Processor) Reconcile(svcCtx *servicecontext.Context, event watch.Event,
	lastKnownGoodEndpoint *string, service *v1.Service, id string,
	wg *sync.WaitGroup,
	clientSet *kubernetes.Clientset,
	egressUpdateFunc func(context.Context, *v1.Service, *instance.Instance) error) (bool, error) {
	if p.serviceLocks == nil {
		return false, fmt.Errorf("service operation lock is not configured")
	}

	result, err := p.reconcileEndpointState(svcCtx, event, lastKnownGoodEndpoint, service, id, wg, clientSet)
	if err != nil || result.skip {
		return result.skip, err
	}

	// Invalidation waits for in-flight activation. It must happen without the
	// Service lock because activation may need that lock to finish.
	if result.invalidateReadiness && svcCtx.ResetReadinessGeneration(result.readinessToInvalidate) {
		p.cleanupEndpointlessService(svcCtx, service, lastKnownGoodEndpoint)
	}

	if result.annotationsChanged && egressUpdateFunc != nil {
		if err := egressUpdateFunc(context.Background(), result.updatedService, result.instance); err != nil {
			log.Error("failed to reconfigure egress", "service", service.Name, "namespace", service.Namespace, "err", err)
		}
	}

	log.Debug("watcher", "provider",
		p.provider.GetLabel(), "service name", service.Name, "namespace", service.Namespace, "endpoints", result.endpointCount, "last endpoint", *lastKnownGoodEndpoint)

	return false, nil
}

// reconcileEndpointState applies the endpoint event and computes the readiness
// transition while serializing all Service state changes for this UID.
func (p *Processor) reconcileEndpointState(svcCtx *servicecontext.Context, event watch.Event,
	lastKnownGoodEndpoint *string, service *v1.Service, id string, wg *sync.WaitGroup,
	clientSet *kubernetes.Clientset) (reconcileResult, error) {
	p.serviceLocks.Lock(service.UID)
	defer func() {
		if err := p.serviceLocks.Unlock(service.UID); err != nil {
			log.Error("failed to release service lock", "uid", service.UID, "err", err)
		}
	}()

	result := reconcileResult{}
	if err := p.applyEvent(svcCtx, event); err != nil {
		return result, err
	}

	endpoints, err := p.worker.getEndpoints(service, id)
	if err != nil {
		return result, fmt.Errorf("[%s] error getting endpoints: %w", p.provider.GetLabel(), err)
	}
	if service.Annotations[kubevip.EgressIPv6] == "true" && !hasV6(endpoints) {
		endpoints = nil
	}
	result.endpointCount = len(endpoints)
	result.instance = p.serviceInstance(service)

	if err := p.worker.setInstanceEndpointsStatus(service, result.instance, endpoints); err != nil {
		log.Error("updating instance", "err", err)
	}

	if len(endpoints) != 0 {
		p.updateLastKnownGoodEndpoint(lastKnownGoodEndpoint, endpoints, service)
		if skip, err := p.makeServiceReady(svcCtx, service, result.instance, wg, "non-empty"); err != nil {
			result.skip = skip
			return result, err
		}
	} else if AllowsReconcileWithoutEndpoints(service) {
		// Explicit opt-in for controllers that create LoadBalancer services without endpoints.
		if skip, err := p.makeServiceReady(svcCtx, service, result.instance, wg, "endpointless"); err != nil {
			result.skip = skip
			return result, err
		}
	} else if svcCtx.IsReady() {
		result.readinessToInvalidate = svcCtx.CurrentReadiness()
		result.invalidateReadiness = true
	}

	annotationEndpoint := *lastKnownGoodEndpoint
	if result.invalidateReadiness {
		// Preserve the old endpoint for teardown, but persist the empty desired
		// endpoint before cleanup resets lastKnownGoodEndpoint.
		annotationEndpoint = ""
	}
	if service.Annotations[kubevip.Egress] == "true" {
		svcCtx.SetEgressEndpoint(annotationEndpoint)
	}
	result.updatedService, result.annotationsChanged = p.updateAnnotations(service, result.instance, &annotationEndpoint, clientSet)
	return result, nil
}

func (p *Processor) makeServiceReady(svcCtx *servicecontext.Context, service *v1.Service,
	inst *instance.Instance, wg *sync.WaitGroup, endpointState string) (bool, error) {
	if err := p.startServiceHandlingIfNeeded(svcCtx, service, inst, wg); err != nil {
		return true, err
	}
	svcCtx.SignalReadiness()
	if p.shouldProcessInstance(service) {
		if err := p.worker.processInstance(svcCtx.Ctx, &svcCtx.ConfiguredNetworks, service, inst); err != nil {
			return false, fmt.Errorf("failed to process %s instance: %w", endpointState, err)
		}
	}
	return false, nil
}

func (p *Processor) cleanupEndpointlessService(svcCtx *servicecontext.Context, service *v1.Service,
	lastKnownGoodEndpoint *string) {
	p.serviceLocks.Lock(service.UID)
	defer func() {
		if err := p.serviceLocks.Unlock(service.UID); err != nil {
			log.Error("failed to release service lock", "uid", service.UID, "err", err)
		}
	}()
	instance := p.serviceInstance(service)
	p.handleNoEndpoints(svcCtx, service, instance, lastKnownGoodEndpoint)
}

// applyEvent updates the provider's view of the objects backing this service.
func (p *Processor) applyEvent(svcCtx *servicecontext.Context, event watch.Event) error {
	if event.Type == watch.Deleted {
		if err := p.provider.DeleteObject(event.Object); err != nil {
			return fmt.Errorf("[%s] error deleting k8s object: %w", p.provider.GetLabel(), err)
		}
		return nil
	}

	if err := p.provider.LoadObject(event.Object, svcCtx.Cancel); err != nil {
		return fmt.Errorf("[%s] error loading k8s object: %w", p.provider.GetLabel(), err)
	}
	return nil
}

// shouldProcessInstance reports whether this node has to program the datapath
// itself, rather than waiting to be told to by a leader election callback.
// WireGuard always reprograms, because its DNAT rules are per-endpoint.
func (p *Processor) shouldProcessInstance(service *v1.Service) bool {
	return (!kubevip.UsesServiceElection(p.config, service) && !p.config.EnableLeaderElection) || p.config.EnableWireguard
}

// handleNoEndpoints tears down everything backing a service that no longer has
// any usable endpoints.
func (p *Processor) handleNoEndpoints(svcCtx *servicecontext.Context, service *v1.Service, inst *instance.Instance, lastKnownGoodEndpoint *string) {
	p.worker.clear(svcCtx.Ctx, &svcCtx.ConfiguredNetworks, lastKnownGoodEndpoint, service, inst)
	stopWorkers := p.config.EnableARP || (p.config.EnableRoutingTable && p.config.EnableLeaderElection)
	if stopWorkers && !kubevip.UsesServiceElection(p.config, service) {
		if inst != nil {
			for _, c := range inst.Clusters {
				c.StopAndWait()
			}
		}
	}
}

func (p *Processor) updateLastKnownGoodEndpoint(lastKnownGoodEndpoint *string, endpoints []string, service *v1.Service) {
	// if we haven't populated one, then do so
	family := utils.IPv4Family
	if service.Annotations[kubevip.EgressIPv6] == "true" {
		family = utils.IPv6Family
	}

	ep := getEndpoint(endpoints, family)

	if *lastKnownGoodEndpoint == "" {
		*lastKnownGoodEndpoint = ep
		return
	}

	// check out previous endpoint exists
	stillExists := false

	for x := range endpoints {
		if endpoints[x] == *lastKnownGoodEndpoint {
			stillExists = true
		}
	}
	// If the last endpoint no longer exists, we cancel our leader Election, and set another endpoint as last known good
	if !stillExists {
		ip := net.ParseIP(*lastKnownGoodEndpoint)
		if (ip.To4() != nil && service.Annotations[kubevip.Egress] == "true") ||
			(ip.To4() == nil && service.Annotations[kubevip.EgressIPv6] == "true") {
			p.worker.removeEgress(service, lastKnownGoodEndpoint)
		}
		// Set our active endpoint to an existing one
		*lastKnownGoodEndpoint = ep
	}
}

func (p *Processor) updateAnnotations(service *v1.Service, inst *instance.Instance, lastKnownGoodEndpoint *string,
	clientSet *kubernetes.Clientset) (*v1.Service, bool) {
	// Set the service accordingly
	if service.Annotations[kubevip.Egress] == "true" {
		if *lastKnownGoodEndpoint != "" {
			ip := net.ParseIP(*lastKnownGoodEndpoint)
			expectIPv6 := service.Annotations[kubevip.EgressIPv6] == "true"
			if ip == nil || (ip.To4() == nil) != expectIPv6 {
				log.Warn("ignoring active endpoint with unexpected address family",
					"service", service.Name,
					"namespace", service.Namespace,
					"endpoint", *lastKnownGoodEndpoint,
					"expected_ipv6", expectIPv6)
				return nil, false
			}
		}

		// Store old values from ServiceSnapshot to detect if annotation actually changed
		// We use the ServiceSnapshot instead of the service parameter because the service parameter
		// may have stale annotations if the last update failed
		var oldEndpoint, oldEndpointIPv6 string
		snapshotFound := false
		if inst != nil {
			if inst.ServiceSnapshot != nil {
				snapshotFound = true
				oldEndpoint = inst.ServiceSnapshot.Annotations[kubevip.ActiveEndpoint]
				oldEndpointIPv6 = inst.ServiceSnapshot.Annotations[kubevip.ActiveEndpointIPv6]
			}
		}
		// Empty annotations in an existing snapshot are meaningful after a zero-endpoint transition.
		if !snapshotFound {
			oldEndpoint = service.Annotations[kubevip.ActiveEndpoint]
			oldEndpointIPv6 = service.Annotations[kubevip.ActiveEndpointIPv6]
		}

		// Determine which annotation to update based on IP version
		var endpoint, endpointIPv6 string
		if service.Annotations[kubevip.EgressIPv6] == "true" && !p.config.EnableEndpoints {
			// IPv6
			endpointIPv6 = *lastKnownGoodEndpoint
			endpoint = oldEndpoint // Preserve existing IPv4 if any
		} else {
			// IPv4
			endpoint = *lastKnownGoodEndpoint
			endpointIPv6 = oldEndpointIPv6 // Preserve existing IPv6 if any
		}

		// Check if annotation actually changed
		annotationChanged := (oldEndpoint != endpoint) || (oldEndpointIPv6 != endpointIPv6)
		if !annotationChanged {
			return nil, false
		}

		// Persist to Kubernetes
		ctx := context.Background()

		if err := p.provider.UpdateServiceAnnotation(ctx, endpoint, endpointIPv6, service, clientSet); err != nil {
			log.Warn("failed to update service annotation", "service", service.Name, "namespace", service.Namespace, "err", err)
			return nil, false
		}

		log.Debug("updated active endpoint annotation", "service", service.Name, "namespace", service.Namespace, "endpoint", *lastKnownGoodEndpoint)

		svcCopy := service.DeepCopy()
		svcCopy.Annotations[kubevip.ActiveEndpoint] = endpoint
		svcCopy.Annotations[kubevip.ActiveEndpointIPv6] = endpointIPv6
		return svcCopy, true
	}
	return nil, false
}

func (p *Processor) startServiceHandlingIfNeeded(svcCtx *servicecontext.Context, service *v1.Service,
	inst *instance.Instance, wg *sync.WaitGroup) error {
	if kubevip.UsesServiceElection(p.config, service) {
		return nil
	}

	if p.config.EnableARP || (p.config.EnableRoutingTable && p.config.EnableLeaderElection) {
		if !svcCtx.IsReady() {
			if inst == nil {
				return fmt.Errorf("[%s] failed to find an instance for service %s/%s", p.provider.GetLabel(), service.Namespace, service.Name)
			}
			if err := StartService(svcCtx.Ctx, service, inst, p.bgpServer, wg); err != nil {
				return fmt.Errorf("start service datapath: %w", err)
			}
		}
	}

	return nil
}

func (p *Processor) startLeaderElection(svcCtx *servicecontext.Context, service *v1.Service, serviceFunc func(*servicecontext.Context, *v1.Service, *sync.WaitGroup, bool) error, wg *sync.WaitGroup) {
	watcherLoops := metrics.WatcherLoops.WithLabelValues("lease")
	watcherLoops.Inc()
	defer watcherLoops.Dec()

	// Track this loop for the lifetime of the goroutine. There has to be at most
	// one per service, so a value above 1 means loops leaked.
	loops := metrics.ServiceElectionLoops.WithLabelValues(service.Namespace, service.Name)
	loops.Inc()
	defer loops.Dec()

	attempts := metrics.ServiceElectionAttemptsTotal.WithLabelValues(service.Namespace, service.Name)

	// This is a blocking function, that will restart (in the event of failure)
	for {
		select {
		case <-svcCtx.Ctx.Done():
			return
		default:
			leaseNamespace, serviceLease := lease.ServiceName(service)
			id := lease.NewID(p.config.LeaderElectionType, leaseNamespace, serviceLease)
			// The lease is retired once its last service is gone, so an absent one means
			// this loop has nothing left to elect for.
			l := p.leaseMgr.Get(id)
			if l == nil {
				return
			}
			l.Lock()

			if !l.Elected.Load() {
				l.Unlock()
				attempts.Inc()
				err := serviceFunc(svcCtx, service, wg, true)
				if err != nil {
					log.Error(err.Error())
				}
			} else {
				l.Unlock()
				time.Sleep(time.Millisecond * 200)
			}
		}
	}
	return p.findServiceInstance(service)
}

// AllowsReconcileWithoutEndpoints reports whether a Service opted in to reconciliation without backends.
func AllowsReconcileWithoutEndpoints(service *v1.Service) bool {
	if service == nil || service.Spec.ExternalTrafficPolicy != v1.ServiceExternalTrafficPolicyTypeCluster {
		return false
	}
	if service.Annotations[kubevip.BGPForwardingNode] == "true" {
		return false
	}

	return strings.EqualFold(service.Annotations[kubevip.AllowReconcileWithoutEndpoints], "true")
}

func hasV6(endpoints []string) bool {
	for _, e := range endpoints {
		ip := net.ParseIP(e)
		if ip != nil {
			if ip.To4() == nil {
				return true
			}
		}
	}
	return false
}

func getEndpoint(endpoints []string, family string) string {
	for _, e := range endpoints {
		ip := net.ParseIP(e)
		if family == utils.IPv4Family && ip.To4() != nil {
			return e
		}
		if family == utils.IPv6Family && ip.To4() == nil {
			return e
		}
	}
	return ""
}
