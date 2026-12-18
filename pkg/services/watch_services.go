package services

import (
	"context"
	"errors"
	"fmt"
	"sync"

	log "log/slog"

	"github.com/kube-vip/kube-vip/pkg/debouncer"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/kube-vip/kube-vip/pkg/trafficmirror"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	"k8s.io/client-go/util/workqueue"
)

const serviceRetryWatcherInitialResourceVersion = "kube-vip-initial"

const concurrentServiceEventWorkers = 4

type serviceEventTask struct {
	uid types.UID
	run func()
}

type serviceEventQueue struct {
	ctx   context.Context
	queue workqueue.TypedInterface[types.NamespacedName]
	mutex sync.Mutex
	tasks map[types.NamespacedName][]*serviceEventTask
	wg    sync.WaitGroup
}

func newServiceEventQueue(ctx context.Context, workers int) *serviceEventQueue {
	q := &serviceEventQueue{
		ctx:   ctx,
		queue: workqueue.NewTyped[types.NamespacedName](),
		tasks: make(map[types.NamespacedName][]*serviceEventTask),
	}
	for range workers {
		q.wg.Go(q.run)
	}
	return q
}

func (q *serviceEventQueue) Add(key types.NamespacedName, uid types.UID, run func()) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	if q.ctx.Err() != nil || q.queue.ShuttingDown() {
		return
	}
	tasks := q.tasks[key]
	task := &serviceEventTask{uid: uid, run: run}
	if len(tasks) != 0 && tasks[len(tasks)-1].uid == uid {
		tasks[len(tasks)-1] = task
	} else {
		tasks = append(tasks, task)
	}
	q.tasks[key] = tasks
	q.queue.Add(key)
}

func (q *serviceEventQueue) run() {
	for {
		key, shutdown := q.queue.Get()
		if shutdown {
			return
		}
		q.runNext(key)
	}
}

func (q *serviceEventQueue) runNext(key types.NamespacedName) {
	defer q.queue.Done(key)
	for {
		task := q.nextTask(key)
		if task == nil {
			return
		}
		if q.ctx.Err() == nil {
			task.run()
		}
	}
}

func (q *serviceEventQueue) nextTask(key types.NamespacedName) *serviceEventTask {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	tasks := q.tasks[key]
	if len(tasks) == 0 {
		delete(q.tasks, key)
		return nil
	}
	task := tasks[0]
	if len(tasks) == 1 {
		delete(q.tasks, key)
	} else {
		q.tasks[key] = tasks[1:]
	}
	return task
}

func (q *serviceEventQueue) Wait() {
	q.queue.ShutDown()
	q.wg.Wait()
	q.mutex.Lock()
	defer q.mutex.Unlock()
	clear(q.tasks)
}

// This function handles the watching of a services endpoints and updates a load balancers endpoint configurations accordingly
func (p *Processor) ServicesWatcher(ctx context.Context, serviceFunc Callback, forcedOnly bool) error {
	if serviceFunc == nil {
		return errServiceCallbackRequired
	}
	// first start port mirroring if enabled
	if err := p.startTrafficMirroringIfEnabled(); err != nil {
		return err
	}
	defer func() {
		// clean up traffic mirror related config
		err := p.stopTrafficMirroringIfEnabled()
		if err != nil {
			log.Error("Stopping traffic mirroring", "err", err)
		}
	}()

	if p.config.ServiceNamespace == "" {
		// v1.NamespaceAll is actually "", but we'll stay with the const in case things change upstream
		p.config.ServiceNamespace = v1.NamespaceAll
		log.Info("(svcs) starting services watcher for all namespaces")
	} else {
		log.Info("(svcs) starting services watcher", "namespace", p.config.ServiceNamespace)
	}
	if err := p.RecoverAddresses(ctx); err != nil {
		log.Warn("skipping kube-vip address recovery", "err", err)
	}

	// Successive restartable watchers feed one channel, so a terminal watch
	// error relists instead of stopping the Service workers and their Leases.
	events := make(chan watch.Event)
	d, err := debouncer.New(events, p.config.DebounceTime)
	if err != nil {
		return fmt.Errorf("failed to create debouncer for endpoints event: %w", err)
	}

	var wg sync.WaitGroup
	watcherCtx, cancelWatcher := context.WithCancelCause(ctx)
	eventQueue := newServiceEventQueue(watcherCtx, concurrentServiceEventWorkers)
	defer func() {
		if d != nil {
			d.Stop()
		}
		eventQueue.Wait()
		wg.Wait()
	}()
	defer cancelWatcher(nil)

	wg.Go(func() {
		defer close(events)
		if err := p.relayServiceEvents(watcherCtx, events); err != nil {
			cancelWatcher(err)
		}
	})

	wg.Go(func() {
		if d != nil {
			if err := d.Start(watcherCtx); err != nil {
				log.Error("(svcs) debouncer, cancelling context", "error", err.Error())
				cancelWatcher(utils.WrapPanicError(err, "service debouncer failed"))
			}
		}
		<-watcherCtx.Done()
		log.Debug("(svcs) watcher context cancelled")
		if d != nil {
			d.Stop()
		}
		p.Stop()
	})

	var ch <-chan watch.Event = events
	if d != nil {
		ch = d.Output()
	}

	// Used for tracking an active endpoint / pod
	for event := range ch {
		metrics.CountServiceWatchEvent.With(prometheus.Labels{"type": string(event.Type)}).Add(1)

		switch event.Type {
		case watch.Added, watch.Modified, watch.Deleted:
			svc, ok := event.Object.(*v1.Service)
			if !ok || svc == nil {
				log.Error("service watcher event failed", "type", event.Type, "error", "unable to parse Kubernetes Service")
				continue
			}
			if event.Type == watch.Deleted && serviceMatchesWatcher(svc, forcedOnly) {
				if _, err := p.cancelPublishedServiceContext(svc.UID); err != nil {
					log.Error("failed to cancel deleted Service context", "service", svc.Name, "namespace", svc.Namespace, "error", err)
				}
			}
			event := event
			key := types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}
			eventQueue.Add(key, svc.UID, func() {
				if err := p.processServiceEvent(watcherCtx, event, serviceFunc, forcedOnly, &wg, cancelWatcher); err != nil {
					cancelWatcher(err)
				}
			})
		default:
		}
	}

	if ctx.Err() != nil {
		return nil
	}
	if watcherErr := context.Cause(watcherCtx); watcherErr != nil {
		return watcherErr
	}
	log.Warn("Stopping watching services for type: LoadBalancer in all namespaces")
	return utils.NewPanicError("service watch channel closed unexpectedly")
}

// relayServiceEvents tracks the forwarded Service set; a relist emits Deleted
// for Services removed while the watch was down and the current set, then
// resumes watching from the List resourceVersion.
func (p *Processor) relayServiceEvents(ctx context.Context, events chan<- watch.Event) error {
	client := p.rwClientSet.CoreV1().Services(p.config.ServiceNamespace)
	listWatch := &cache.ListWatch{
		WatchFuncWithContext: func(watchCtx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if opts.ResourceVersion == serviceRetryWatcherInitialResourceVersion {
				opts.ResourceVersion = ""
			}
			return utils.GoneAsWatchError(utils.WatchWithAuthRetry(watchCtx, func(ctx context.Context) (watch.Interface, error) {
				return client.Watch(ctx, opts)
			}))
		},
	}
	known := make(map[types.UID]*v1.Service)
	observe := func(event watch.Event) {
		if svc, ok := event.Object.(*v1.Service); ok {
			if event.Type == watch.Deleted {
				delete(known, svc.UID)
			} else {
				known[svc.UID] = svc
			}
		}
	}
	send := func(event watch.Event) error {
		observe(event)
		select {
		case events <- event:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	start := func(relist bool) (watch.Interface, error) {
		resourceVersion := serviceRetryWatcherInitialResourceVersion
		if relist {
			list, err := client.List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			listed := make(map[types.UID]bool, len(list.Items))
			for i := range list.Items {
				listed[list.Items[i].UID] = true
			}
			for uid, svc := range known {
				if !listed[uid] {
					if err := send(watch.Event{Type: watch.Deleted, Object: svc}); err != nil {
						return nil, err
					}
				}
			}
			for i := range list.Items {
				eventType := watch.Added
				if known[list.Items[i].UID] != nil {
					eventType = watch.Modified
				}
				if err := send(watch.Event{Type: eventType, Object: &list.Items[i]}); err != nil {
					return nil, err
				}
			}
			resourceVersion = list.ResourceVersion
		}
		rw, err := watchtools.NewRetryWatcherWithContext(ctx, resourceVersion, listWatch)
		if err != nil {
			return nil, utils.WrapPanicError(err, "error creating services watcher")
		}
		return rw, nil
	}
	return relayWatch(ctx, "services", events, start, observe)
}

func (p *Processor) processServiceEvent(ctx context.Context, event watch.Event, serviceFunc Callback, forcedOnly bool,
	wg *sync.WaitGroup, cancelWatcher context.CancelCauseFunc) error {
	var err error
	switch event.Type {
	case watch.Added, watch.Modified:
		err = p.Reconcile(ctx, event, serviceFunc, forcedOnly, wg, cancelWatcher)
		if utils.IsPanicError(err) {
			return fmt.Errorf("reconcile service error: %w", err)
		}
	case watch.Deleted:
		err = p.Delete(event, forcedOnly)
		if utils.IsPanicError(err) {
			return fmt.Errorf("delete service error: %w", err)
		}
	}
	if err != nil {
		if errors.Is(err, errServiceAddressPending) {
			// The address controller publishes the address in a later Modified event.
			log.Debug("service has no load-balancer address yet, waiting for update",
				"type", event.Type, "error", err)
			return nil
		}
		log.Error("service watcher event failed", "type", event.Type, "error", err)
	}
	return nil
}

func lbClassFilterLegacy(svc *v1.Service, config *kubevip.Config) bool {
	if svc == nil {
		log.Info("(svcs) service is nil, ignoring")
		return true
	}
	if svc.Spec.LoadBalancerClass != nil {
		// if this isn't nil then it has been configured, check if it the kube-vip loadBalancer class
		if *svc.Spec.LoadBalancerClass != config.LoadBalancerClassName {
			log.Info("(svcs) specified the wrong loadBalancer class", "service name", svc.Name, "lbClass", *svc.Spec.LoadBalancerClass)
			return true
		}
	} else if config.LoadBalancerClassOnly {
		// if kube-vip is configured to only recognize services with kube-vip's lb class, then ignore the services without any lb class
		log.Info("(svcs) kube-vip configured to only recognize services with kube-vip's lb class but the service didn't specify any loadBalancer class, ignoring", "service name", svc.Name)
		return true
	}
	return false
}

func lbClassFilter(svc *v1.Service, config *kubevip.Config) bool {
	if svc == nil {
		log.Info("(svcs) service is nil, ignoring")
		return true
	}
	if svc.Spec.LoadBalancerClass == nil && config.LoadBalancerClassName != "" {
		log.Info("(svcs) no loadBalancer class, ignoring", "service name", svc.Name, "expected lbClass", config.LoadBalancerClassName)
		return true
	}
	if svc.Spec.LoadBalancerClass == nil && config.LoadBalancerClassName == "" {
		return false
	}
	if *svc.Spec.LoadBalancerClass != config.LoadBalancerClassName {
		log.Info("(svcs) specified wrong loadBalancer class, ignoring", "service name", svc.Name, "wrong lbClass", *svc.Spec.LoadBalancerClass, "expected lbClass", config.LoadBalancerClassName)
		return true
	}
	return false
}

func (p *Processor) serviceInterface() string {
	svcIf := p.config.Interface
	if p.config.ServicesInterface != "" {
		svcIf = p.config.ServicesInterface
	}
	return svcIf
}

func (p *Processor) startTrafficMirroringIfEnabled() error {
	if p.config.MirrorDestInterface != "" {
		svcIf := p.serviceInterface()
		log.Info("mirroring traffic", "src", svcIf, "dest", p.config.MirrorDestInterface)
		if err := trafficmirror.MirrorTrafficFromNIC(svcIf, p.config.MirrorDestInterface); err != nil {
			return err
		}
	} else {
		log.Debug("skip starting traffic mirroring since it's not enabled.")
	}
	return nil
}

func (p *Processor) stopTrafficMirroringIfEnabled() error {
	if p.config.MirrorDestInterface != "" {
		svcIf := p.serviceInterface()
		log.Info("clean up qdisc config", "interface", svcIf)
		if err := trafficmirror.CleanupQDSICFromNIC(svcIf); err != nil {
			return err
		}
	} else {
		log.Debug("skip stopping traffic mirroring since it's not enabled.")
	}
	return nil
}
