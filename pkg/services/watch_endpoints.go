package services

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	log "log/slog"

	"github.com/kube-vip/kube-vip/pkg/debouncer"
	"github.com/kube-vip/kube-vip/pkg/endpoints"
	"github.com/kube-vip/kube-vip/pkg/endpoints/providers"
	"github.com/kube-vip/kube-vip/pkg/instance"
	"github.com/kube-vip/kube-vip/pkg/servicecontext"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/kube-vip/kube-vip/pkg/vip"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
)

func (p *Processor) watchEndpoint(svcCtx *servicecontext.Context, id string, service *v1.Service,
	provider providers.Provider, cancelWatcher context.CancelCauseFunc) error {
	log.Info("watching", "provider", provider.GetLabel(), "service_name", service.Name, "namespace", service.Namespace)
	// Successive restartable watchers feed one channel: a terminal watch error
	// restarts the watch from a fresh list and keeps this Service running.
	events := make(chan watch.Event)
	d, err := debouncer.New(events, p.config.DebounceTime)
	if err != nil {
		return utils.WrapPanicError(err, "failed to create debouncer for endpoints event")
	}

	var wg sync.WaitGroup
	stopChan := make(chan any)

	defer func() {
		close(stopChan)
		if d != nil {
			d.Stop()
		}
		wg.Wait()
	}()

	// known mirrors the objects forwarded to the provider, so a relist can
	// replace the provider's set with the List snapshot.
	known := make(map[string]runtime.Object)
	observe := func(event watch.Event) {
		if object, err := meta.Accessor(event.Object); err == nil {
			if event.Type == watch.Deleted {
				delete(known, object.GetName())
			} else {
				known[object.GetName()] = event.Object
			}
		}
	}
	// A relist snapshot bypasses the debouncer and is reconciled once, after
	// all its objects are applied.
	snapshots := make(chan []watch.Event)
	var relayErr error
	wg.Go(func() {
		defer close(events)
		// Every attempt starts from a List snapshot, so a 410 at watch open
		// ends the watcher and the next attempt relists.
		relayErr = relayWatch(svcCtx.Ctx, provider.GetLabel(), events, func(bool) (watch.Interface, error) {
			objects, rw, err := provider.Relist(svcCtx.Ctx, p.rwClientSet, service)
			if err != nil {
				return nil, err
			}
			listed := make(map[string]bool, len(objects))
			for _, object := range objects {
				if accessor, err := meta.Accessor(object); err == nil {
					listed[accessor.GetName()] = true
				}
			}
			// Apply listed objects before deletions so a full replacement of
			// the slices never passes through an empty endpoint set.
			var snapshot []watch.Event
			for _, object := range objects {
				eventType := watch.Added
				if accessor, err := meta.Accessor(object); err == nil && known[accessor.GetName()] != nil {
					eventType = watch.Modified
				}
				snapshot = append(snapshot, watch.Event{Type: eventType, Object: object})
			}
			for name, object := range known {
				if !listed[name] {
					snapshot = append(snapshot, watch.Event{Type: watch.Deleted, Object: object})
				}
			}
			for _, event := range snapshot {
				observe(event)
			}
			// Barrier: deliver events still held by the debouncer from the
			// previous watch first, so they cannot overwrite the snapshot.
			if d != nil {
				if err := d.Flush(svcCtx.Ctx); err != nil {
					rw.Stop()
					return nil, err
				}
			}
			if len(snapshot) != 0 {
				select {
				case snapshots <- snapshot:
				case <-svcCtx.Ctx.Done():
					rw.Stop()
					return nil, svcCtx.Ctx.Err()
				}
			}
			return rw, nil
		}, observe)
	})

	wg.Go(func() {
		if d != nil {
			if err := d.Start(svcCtx.Ctx); err != nil {
				log.Error("[endpoint watcher] debouncer, cancelling context", "error", err.Error())
				if svcCtx.Ctx.Err() == nil {
					cancelWatcher(utils.WrapPanicError(err, "[%s] endpoint debouncer failed", provider.GetLabel()))
				}
				svcCtx.Cancel()
			}
		}
		select {
		case <-svcCtx.Ctx.Done():
			log.Debug("[endpoint watcher] context cancelled", "provider", provider.GetLabel())
		case <-stopChan:
			svcCtx.Cancel()
			log.Debug("[endpoint watcher] exiting endpoint watcher", "namespace", service.Namespace, "service", service.Name, "provider", provider.GetLabel())
		}
	})

	epProcessor := endpoints.NewEndpointProcessor(p.config, provider, p.bgpServer, p.findServiceInstance, p.TunnelMgr, p.routeMgr, p.serviceLock, p.clientSet)

	var ch <-chan watch.Event = events
	if d != nil {
		ch = d.Output()
	}

	var lastKnownGoodEndpoint string
	var probeRetry <-chan time.Time
	var retryEvent watch.Event
events:
	for {
		var event watch.Event
		select {
		case <-svcCtx.Ctx.Done():
			break events
		case <-probeRetry:
			// Reconcile the most recent endpoint state on this watcher. A newer
			// endpoint event or list snapshot supersedes the pending attempt.
			event = retryEvent
		case snapshot := <-snapshots:
			for _, object := range snapshot[:len(snapshot)-1] {
				if err := epProcessor.ApplyEvent(svcCtx, service, object); err != nil {
					log.Error("endpoint snapshot apply failed", "provider", provider.GetLabel(), "type", object.Type, "error", err)
				}
			}
			event = snapshot[len(snapshot)-1]
		case next, ok := <-ch:
			if !ok {
				break events
			}
			event = next
		}
		// We need to inspect the event and get ResourceVersion out of it
		switch event.Type {

		case watch.Added, watch.Modified, watch.Deleted:
			if event.Type == watch.Deleted {
				log.Info("[endpoint watcher] endpoint object deleted", "provider", provider.GetLabel(), "service name", service.Name, "namespace", service.Namespace)
			}

			restart, err := epProcessor.Reconcile(svcCtx, event, &lastKnownGoodEndpoint, service, id,
				&wg, p.clientSet, func(ctx context.Context, service *v1.Service, inst *instance.Instance) error {
					return p.updateEgressConfiguration(ctx, svcCtx, service, inst)
				})
			if errors.Is(err, vip.ErrServiceIPv4Probe) {
				if probeRetry == nil {
					log.Warn("Service VIP activation deferred", "service", service.Name, "namespace", service.Namespace, "err", err)
				}
				retryEvent = event
				probeRetry = time.After(time.Second)
				continue
			}
			probeRetry = nil
			retryEvent = watch.Event{}
			if restart {
				continue
			}
			if err != nil {
				eventErr := fmt.Errorf("[%s] error while processing %s event: %w", provider.GetLabel(), event.Type, err)
				if utils.IsPanicError(err) {
					return eventErr
				}
				log.Error("endpoint watcher event failed", "provider", provider.GetLabel(), "type", event.Type, "error", eventErr)
				continue
			}
		}
	}
	if svcCtx.Ctx.Err() != nil {
		return nil
	}
	log.Info("[endpoint watcher] stopping watching", "provider", provider.GetLabel(), "service name", service.Name, "namespace", service.Namespace)
	if relayErr != nil {
		return relayErr
	}
	return utils.NewPanicError("[%s] endpoint watch channel closed unexpectedly for service %s/%s", provider.GetLabel(), service.Namespace, service.Name)
}
