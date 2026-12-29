package providers

import (
	"context"
	"fmt"

	log "log/slog"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/utils"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	"k8s.io/client-go/util/retry"
)

type Endpointslices struct {
	label  string
	slices map[string]*discoveryv1.EndpointSlice
}

func NewEndpointslices() Provider {
	return &Endpointslices{
		label:  "endpointslices",
		slices: make(map[string]*discoveryv1.EndpointSlice),
	}
}

func (ep *Endpointslices) CreateRetryWatcher(ctx context.Context, clientSet *kubernetes.Clientset,
	service *v1.Service) (*watchtools.RetryWatcher, error) {
	return ep.createRetryWatcher(ctx, clientSet, service, retryWatcherInitialResourceVersion, false)
}

func endpointSliceSelector(service *v1.Service) string {
	return labels.Set(map[string]string{"kubernetes.io/service-name": service.Name}).String()
}

// Relist returns the Service's current EndpointSlices and a watcher that
// resumes from the List resourceVersion.
func (ep *Endpointslices) Relist(ctx context.Context, clientSet *kubernetes.Clientset,
	service *v1.Service) ([]runtime.Object, *watchtools.RetryWatcher, error) {
	list, err := clientSet.DiscoveryV1().EndpointSlices(service.Namespace).List(ctx,
		metav1.ListOptions{LabelSelector: endpointSliceSelector(service)})
	if err != nil {
		return nil, nil, err
	}
	objects := make([]runtime.Object, 0, len(list.Items))
	for i := range list.Items {
		objects = append(objects, &list.Items[i])
	}
	rw, err := ep.createRetryWatcher(ctx, clientSet, service, list.ResourceVersion, true)
	if err != nil {
		return nil, nil, utils.WrapPanicError(err, "[%s] relist", ep.label)
	}
	return objects, rw, nil
}

func (ep *Endpointslices) createRetryWatcher(ctx context.Context, clientSet *kubernetes.Clientset,
	service *v1.Service, resourceVersion string, goneEndsWatch bool) (*watchtools.RetryWatcher, error) {
	labelSelectorString := endpointSliceSelector(service)

	rw, err := watchtools.NewRetryWatcherWithContext(ctx, resourceVersion, &cache.ListWatch{
		WatchFuncWithContext: func(watchCtx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if opts.ResourceVersion == retryWatcherInitialResourceVersion {
				opts.ResourceVersion = ""
			}
			opts.LabelSelector = labelSelectorString
			w, err := clientSet.DiscoveryV1().EndpointSlices(service.Namespace).Watch(watchCtx, opts)
			if goneEndsWatch {
				return utils.GoneAsWatchError(w, err)
			}
			return w, err
		},
	})
	if err != nil {
		return nil, fmt.Errorf("[%s] error creating endpointslices watcher: %s", ep.label, err.Error())
	}

	return rw, nil
}

func (ep *Endpointslices) LoadObject(endpoints runtime.Object, cancel context.CancelFunc) error {
	eps, ok := endpoints.(*discoveryv1.EndpointSlice)
	if !ok {
		cancel()
		return fmt.Errorf("[%s] error casting endpoints to v1.Endpoints struct", ep.label)
	}

	if ep.slices == nil {
		ep.slices = make(map[string]*discoveryv1.EndpointSlice)
	}
	ep.slices[eps.Name] = eps.DeepCopy()

	return nil
}

func (ep *Endpointslices) DeleteObject(endpoints runtime.Object) error {
	eps, ok := endpoints.(*discoveryv1.EndpointSlice)
	if !ok {
		return fmt.Errorf("[%s] unable to parse Kubernetes object", ep.GetLabel())
	}
	delete(ep.slices, eps.Name)
	return nil
}

// isUsable reports whether an endpoint should receive traffic: it is either
// serving or, unless its Pod is terminating, ready.
//
// Serving keeps a terminating Pod that still passes its readiness probe usable.
// Once such a Pod stops serving it is dropped, so its route goes away while the
// Pod deals with the last traffic already sent to it.
//
// Ready covers Services with publishNotReadyAddresses, where the EndpointSlice
// controller marks every endpoint ready, terminating or not, while Serving keeps
// tracking the Pod's readiness. Workloads that have to reach their peers through
// the Service before they become ready depend on those endpoints.
//
// Per the EndpointConditions godoc a nil Serving defers to Ready, a nil Ready is
// an unknown state that consumers should interpret as ready, and a nil
// Terminating should be interpreted as false.
func isUsable(conditions discoveryv1.EndpointConditions) bool {
	serving := conditions.Serving
	if serving == nil {
		serving = conditions.Ready
	}
	if serving == nil || *serving {
		return true
	}
	ready := conditions.Ready != nil && *conditions.Ready
	terminating := conditions.Terminating != nil && *conditions.Terminating
	return ready && !terminating
}

func (ep *Endpointslices) GetAllEndpoints() ([]string, error) {
	result := []string{}
	for _, eps := range ep.slices {
		for _, e := range eps.Endpoints {
			if !isUsable(e.Conditions) {
				continue
			}
			result = append(result, e.Addresses...)
		}
	}
	return result, nil
}

func (ep *Endpointslices) GetLocalEndpoints(id string, _ *kubevip.Config) ([]string, error) {
	var localEndpoints []string
	for _, eps := range ep.slices {
		for _, endpoint := range eps.Endpoints {
			if !isUsable(endpoint.Conditions) {
				continue
			}
			for _, address := range endpoint.Addresses {
				// 1. Compare the Nodename
				if endpoint.NodeName != nil && id == *endpoint.NodeName {
					if endpoint.Hostname != nil {
						log.Debug("found endpoint", "provider", ep.label, "ip", address, "hostname", *endpoint.Hostname, "nodename", *endpoint.NodeName)
					} else {
						log.Debug("found endpoint", "provider", ep.label, "ip", address, "nodename", *endpoint.NodeName)
					}
					localEndpoints = append(localEndpoints, address)
					continue
				}

				// 2. Compare the Hostname (only useful if endpoint.NodeName is not available)
				if endpoint.NodeName == nil && endpoint.Hostname != nil && id == *endpoint.Hostname {
					log.Debug("found endpoint", "provider", ep.label, "ip", address, "hostname", *endpoint.Hostname)
					localEndpoints = append(localEndpoints, address)
				}
			}
		}
	}
	return localEndpoints, nil
}

func (ep *Endpointslices) UpdateServiceAnnotation(ctx context.Context, endpoint, endpointIPv6 string, service *v1.Service, clientSet *kubernetes.Clientset) error {
	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Retrieve the latest version of Deployment before attempting update
		// RetryOnConflict uses exponential backoff to avoid exhausting the apiserver
		currentService, err := clientSet.CoreV1().Services(service.Namespace).Get(ctx, service.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}

		currentServiceCopy := currentService.DeepCopy()
		if currentServiceCopy.Annotations == nil {
			currentServiceCopy.Annotations = make(map[string]string)
		}

		currentServiceCopy.Annotations[kubevip.ActiveEndpoint] = endpoint
		currentServiceCopy.Annotations[kubevip.ActiveEndpointIPv6] = endpointIPv6

		_, err = clientSet.CoreV1().Services(currentService.Namespace).Update(ctx, currentServiceCopy, metav1.UpdateOptions{})
		if err != nil {
			log.Error("error updating Service Spec", "provider", ep.label, "service name", currentServiceCopy.Name, "err", err)
			return err
		}
		return nil
	})

	if retryErr != nil {
		log.Error("failed to set Services", "provider", ep.label, "err", retryErr)
		return retryErr
	}
	return nil
}

func (ep *Endpointslices) GetLabel() string {
	return ep.label
}

func (ep *Endpointslices) GetEndpointNodes() map[string][]string {
	nodes := make(map[string][]string)
	for _, slice := range ep.slices {
		for _, endpoint := range slice.Endpoints {
			if !isUsable(endpoint.Conditions) || endpoint.NodeName == nil || *endpoint.NodeName == "" {
				continue
			}
			nodes[*endpoint.NodeName] = append(nodes[*endpoint.NodeName], endpoint.Addresses...)
		}
	}
	return nodes
}

func (ep *Endpointslices) ResolvePort(servicePort v1.ServicePort) int32 {
	return ResolvePortWithLookup(servicePort, func(name string) int32 {
		for _, eps := range ep.slices {
			for _, p := range eps.Ports {
				if p.Name != nil && *p.Name == name && p.Port != nil {
					return *p.Port
				}
			}
		}
		return 0
	})
}
