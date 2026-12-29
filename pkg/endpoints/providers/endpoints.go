package providers

import (
	"context"
	"fmt"
	"strings"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	"k8s.io/client-go/util/retry"

	log "log/slog"
)

type Endpoints struct {
	label string
	//nolint:staticcheck // SA1019 endpoints are moving to an opt-in only
	endpoints *v1.Endpoints
}

func NewEndpoints() Provider {
	return &Endpoints{
		label: "endpoints",
	}
}

func (ep *Endpoints) CreateRetryWatcher(ctx context.Context, clientSet *kubernetes.Clientset,
	service *v1.Service) (*watchtools.RetryWatcher, error) {
	return ep.createRetryWatcher(ctx, clientSet, service, retryWatcherInitialResourceVersion, false)
}

// Relist returns the Service's current Endpoints object (if any) and a
// watcher that resumes from the List resourceVersion.
func (ep *Endpoints) Relist(ctx context.Context, clientSet *kubernetes.Clientset,
	service *v1.Service) ([]runtime.Object, *watchtools.RetryWatcher, error) {
	list, err := clientSet.CoreV1().Endpoints(service.Namespace).List(ctx,
		metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", service.Name).String()})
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

func (ep *Endpoints) createRetryWatcher(ctx context.Context, clientSet *kubernetes.Clientset,
	service *v1.Service, resourceVersion string, goneEndsWatch bool) (*watchtools.RetryWatcher, error) {
	fieldSelector := fields.OneTermEqualSelector("metadata.name", service.Name).String()

	rw, err := watchtools.NewRetryWatcherWithContext(ctx, resourceVersion, &cache.ListWatch{
		WatchFuncWithContext: func(watchCtx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if opts.ResourceVersion == retryWatcherInitialResourceVersion {
				opts.ResourceVersion = ""
			}
			opts.FieldSelector = fieldSelector
			w, err := clientSet.CoreV1().Endpoints(service.Namespace).Watch(watchCtx, opts)
			if goneEndsWatch {
				return utils.GoneAsWatchError(w, err)
			}
			return w, err
		},
	})

	if err != nil {
		return nil, fmt.Errorf("error creating endpoint watcher: %s", err.Error())
	}

	return rw, nil
}

func (ep *Endpoints) LoadObject(endpoints runtime.Object, cancel context.CancelFunc) error {
	//nolint:staticcheck // SA1019 endpoints have to be explicitly requested now
	eps, ok := endpoints.(*v1.Endpoints)
	if !ok {
		cancel()
		return fmt.Errorf("[%s] unable to parse Kubernetes services from API watcher", ep.GetLabel())
	}
	ep.endpoints = eps
	return nil
}

// DeleteObject drops the tracked object. A service is backed by exactly one
// v1.Endpoints object, so there is nothing to match on and the cache is reset.
func (ep *Endpoints) DeleteObject(endpoints runtime.Object) error {
	//nolint:staticcheck // SA1019 endpoints have to be explicitly requested now
	if _, ok := endpoints.(*v1.Endpoints); !ok {
		return fmt.Errorf("[%s] unable to parse Kubernetes object", ep.GetLabel())
	}
	//nolint:staticcheck // SA1019 endpoints have to be explicitly requested now
	ep.endpoints = &v1.Endpoints{}
	return nil
}

func (ep *Endpoints) GetAllEndpoints() ([]string, error) {
	result := []string{}
	for subset := range ep.endpoints.Subsets {
		for address := range ep.endpoints.Subsets[subset].Addresses {
			addr := strings.Split(ep.endpoints.Subsets[subset].Addresses[address].IP, "/")
			result = append(result, addr[0])
		}
	}

	return result, nil
}

func (ep *Endpoints) GetLocalEndpoints(id string, _ *kubevip.Config) ([]string, error) {
	var localEndpoints []string

	for _, subset := range ep.endpoints.Subsets {
		for _, address := range subset.Addresses {
			log.Debug("processing endpoint", "label", ep.label, "ip", address.IP)

			// 1. Compare the Nodename
			if address.NodeName != nil && id == *address.NodeName {
				log.Debug("found local endpoint", "label", ep.label, "ip", address.IP, "hostname", address.Hostname, "nodename", *address.NodeName)
				localEndpoints = append(localEndpoints, address.IP)
				continue
			}
			// 2. Compare the Hostname (only useful if address.NodeName is not available)
			if address.NodeName == nil && id == address.Hostname {
				log.Debug("found local endpoint", "label", ep.label, "ip", address.IP, "hostname", address.Hostname)
				localEndpoints = append(localEndpoints, address.IP)
				continue
			}
		}
	}
	return localEndpoints, nil
}

func (ep *Endpoints) UpdateServiceAnnotation(ctx context.Context, endpoint string, _ string, service *v1.Service, clientSet *kubernetes.Clientset) error {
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

		_, err = clientSet.CoreV1().Services(currentService.Namespace).Update(ctx, currentServiceCopy, metav1.UpdateOptions{})
		if err != nil {
			log.Error("error updating Service Spec", "label", ep.GetLabel(), "name", currentServiceCopy.Name, "err", err)
			return err
		}
		return nil
	})

	if retryErr != nil {
		log.Error("failed to set Services", "label", ep.GetLabel(), "err", retryErr)
		return retryErr
	}
	return nil
}

func (ep *Endpoints) GetLabel() string {
	return ep.label
}

func (ep *Endpoints) GetEndpointNodes() map[string][]string {
	nodes := make(map[string][]string)
	if ep.endpoints == nil {
		return nodes
	}
	for _, subset := range ep.endpoints.Subsets {
		for _, address := range subset.Addresses {
			if address.NodeName != nil && *address.NodeName != "" {
				nodes[*address.NodeName] = append(nodes[*address.NodeName], address.IP)
			}
		}
	}
	return nodes
}

func (ep *Endpoints) ResolvePort(servicePort v1.ServicePort) int32 {
	return ResolvePortWithLookup(servicePort, func(name string) int32 {
		for _, subset := range ep.endpoints.Subsets {
			for _, p := range subset.Ports {
				if p.Name == name {
					return p.Port
				}
			}
		}
		return 0
	})
}
