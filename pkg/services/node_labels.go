package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	log "log/slog"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/node"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const nodeLabelReconcileInterval = 2 * time.Minute

// nodeLabelPatchTimeout bounds a node label patch of the label sweeps. Owners
// claiming one of its labels wait for that patch, so it must stay short.
const nodeLabelPatchTimeout = 5 * time.Second

// RunNodeLabelReconcile periodically reconciles the node labels of this
// process until ctx ends.
func (p *Processor) RunNodeLabelReconcile(ctx context.Context, nodeLabels node.LabelReader) {
	if !p.reconcilesNodeLabels() || nodeLabels == nil {
		return
	}
	ticker := time.NewTicker(nodeLabelReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := p.reconcileNodeLabels(ctx, nodeLabels); err != nil {
				log.Warn("reconciling node labels", "err", err)
			}
		}
	}
}

func (p *Processor) reconcilesNodeLabels() bool {
	return p != nil && p.config != nil && p.config.EnableNodeLabeling && p.clientSet != nil &&
		(p.config.EnableServices || p.config.EnableControlPlane)
}

// reconcileNodeLabels restores the missing labels of the leading control
// plane and removes the stale node labels of this process.
func (p *Processor) reconcileNodeLabels(ctx context.Context, nodeLabels node.LabelReader) error {
	labels, err := nodeLabels.Labels(ctx, "")
	if err != nil {
		return err
	}
	restoreErr := p.restoreControlPlaneNodeLabels(ctx, nodeLabels, labels)
	return errors.Join(restoreErr, p.removeStaleNodeLabels(ctx, nodeLabels, labels))
}

// restoreControlPlaneNodeLabels adds the labels claimed by the control plane
// that labels lacks, e.g. after adding them failed when it started leading.
// The add is marked as in flight, so the control plane releasing its claim
// meanwhile removes the labels again once the add is done.
func (p *Processor) restoreControlPlaneNodeLabels(ctx context.Context, nodeLabels node.LabelReader, labels map[string]string) error {
	p.nodeLabelMu.Lock()
	missing := map[string]string{}
	for key, value := range p.nodeLabelClaims[controlPlaneLabelOwner] {
		if current, found := labels[key]; (!found || current != value) && p.nodeLabelPatches[key] == nil {
			missing[key] = value
		}
	}
	if len(missing) == 0 {
		p.nodeLabelMu.Unlock()
		return nil
	}
	done := p.markNodeLabelPatchLocked(missing)
	p.nodeLabelMu.Unlock()
	defer done()

	log.Info("restoring the node label of the leading control plane", "labels", missing)
	ctx, cancel := context.WithTimeout(ctx, nodeLabelPatchTimeout)
	defer cancel()
	return nodeLabels.AddLabelWithContext(ctx, missing)
}

// RemoveStaleNodeLabels removes the node labels of this process that nothing
// claims: service-provided labels of Services this process does not provide,
// preserving labels handled by another kube-vip deployment on the same node,
// and kube-vip.io/has-ip while the control plane of this process does not lead.
func (p *Processor) RemoveStaleNodeLabels(ctx context.Context, nodeLabels node.LabelReader) error {
	if !p.reconcilesNodeLabels() || nodeLabels == nil {
		return nil
	}
	labels, err := nodeLabels.Labels(ctx, "")
	if err != nil {
		return err
	}
	return p.removeStaleNodeLabels(ctx, nodeLabels, labels)
}

func (p *Processor) removeStaleNodeLabels(ctx context.Context, nodeLabels node.LabelReader, labels map[string]string) error {
	prefix := kubevip.ServiceProvided + "/"
	candidates := map[string]string{}
	for key, value := range labels {
		if (p.config.EnableServices && strings.HasPrefix(key, prefix)) || (p.config.EnableControlPlane && key == kubevip.HasIP) {
			candidates[key] = value
		}
	}
	p.dropClaimedNodeLabels(candidates)

	stale := map[string]string{}
	var services map[types.NamespacedName]*v1.Service
	var listErr error
	for key, value := range candidates {
		if key == kubevip.HasIP {
			stale[key] = value
			continue
		}
		name, namespace, ok := strings.Cut(strings.TrimPrefix(key, prefix), ".")
		if !ok || name == "" || namespace == "" {
			continue
		}
		if services == nil && listErr == nil {
			if services, listErr = p.listServices(ctx); listErr != nil {
				listErr = fmt.Errorf("list Services for stale node labels: %w", listErr)
			}
		}
		if listErr == nil && p.isStaleServiceLabel(services, namespace, name) {
			stale[key] = value
		}
	}
	return errors.Join(listErr, p.removeUnclaimedNodeLabels(ctx, stale, boundedNodeLabelRemoval(nodeLabels)))
}

// loadBalancerServiceSelector limits Service lists to LoadBalancers, the only
// Services that get node labels.
const loadBalancerServiceSelector = "spec.type=" + string(v1.ServiceTypeLoadBalancer)

// listServices returns the LoadBalancer Services in the namespace scope of
// this instance. API servers before Kubernetes 1.31 reject the spec.type field
// selector and are listed unfiltered; callers skip other Services anyway.
func (p *Processor) listServices(ctx context.Context) (map[types.NamespacedName]*v1.Service, error) {
	client := p.clientSet.CoreV1().Services(p.config.ServiceNamespace)
	list, err := client.List(ctx, metav1.ListOptions{FieldSelector: loadBalancerServiceSelector})
	if apierrors.IsBadRequest(err) {
		list, err = client.List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		return nil, err
	}
	services := make(map[types.NamespacedName]*v1.Service, len(list.Items))
	for index := range list.Items {
		svc := &list.Items[index]
		services[types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}] = svc
	}
	return services, nil
}

// claimNodeLabels records labels as provided by owner. It waits until no patch
// of these labels is in flight, and marks them as in flight until the returned
// function is called, which the caller does once its AddLabel patch is done.
// The caller must hold the Service lock when owner is a Service instance UID.
func (p *Processor) claimNodeLabels(ctx context.Context, owner types.UID, labels map[string]string) (func(), error) {
	p.nodeLabelMu.Lock()
	defer p.nodeLabelMu.Unlock()
	for {
		waited, err := p.waitForNodeLabelPatchesLocked(ctx, labels)
		if err != nil {
			return nil, err
		}
		if !waited {
			break
		}
	}
	if p.nodeLabelClaims == nil {
		p.nodeLabelClaims = make(map[types.UID]map[string]string)
	}
	p.nodeLabelClaims[owner] = labels
	return p.markNodeLabelPatchLocked(labels), nil
}

// releaseNodeLabels drops the labels claimed by owner. The caller must hold
// the Service lock when owner is a Service instance UID.
func (p *Processor) releaseNodeLabels(owner types.UID) {
	p.nodeLabelMu.Lock()
	defer p.nodeLabelMu.Unlock()
	delete(p.nodeLabelClaims, owner)
}

func (p *Processor) dropClaimedNodeLabels(labels map[string]string) {
	p.nodeLabelMu.Lock()
	defer p.nodeLabelMu.Unlock()
	p.dropClaimedNodeLabelsLocked(labels)
}

func (p *Processor) dropClaimedNodeLabelsLocked(labels map[string]string) {
	for _, claimed := range p.nodeLabelClaims {
		for key := range claimed {
			delete(labels, key)
		}
	}
}

// waitForNodeLabelPatchesLocked waits for an in-flight patch of any of labels
// and reports whether it waited. The caller holds nodeLabelMu; it is released
// while waiting and held again on return.
func (p *Processor) waitForNodeLabelPatchesLocked(ctx context.Context, labels map[string]string) (bool, error) {
	var inFlight chan struct{}
	for key := range labels {
		if inFlight = p.nodeLabelPatches[key]; inFlight != nil {
			break
		}
	}
	if inFlight == nil {
		return false, nil
	}
	p.nodeLabelMu.Unlock()
	defer p.nodeLabelMu.Lock()
	select {
	case <-inFlight:
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// markNodeLabelPatchLocked marks a patch of labels as in flight until the
// returned function is called. The caller holds nodeLabelMu.
func (p *Processor) markNodeLabelPatchLocked(labels map[string]string) func() {
	if p.nodeLabelPatches == nil {
		p.nodeLabelPatches = make(map[string]chan struct{})
	}
	inFlight := make(chan struct{})
	keys := slices.Collect(maps.Keys(labels))
	for _, key := range keys {
		p.nodeLabelPatches[key] = inFlight
	}
	return func() {
		p.nodeLabelMu.Lock()
		defer p.nodeLabelMu.Unlock()
		for _, key := range keys {
			if p.nodeLabelPatches[key] == inFlight {
				delete(p.nodeLabelPatches, key)
			}
		}
		close(inFlight)
	}
}

// removeUnclaimedNodeLabels removes with remove the labels no owner claims.
// It waits for in-flight patches of these labels and marks its own removal as
// in flight, so an owner claiming a label meanwhile adds it again afterwards.
func (p *Processor) removeUnclaimedNodeLabels(ctx context.Context, labels map[string]string,
	remove func(context.Context, map[string]string) error) error {
	labels = maps.Clone(labels)
	p.nodeLabelMu.Lock()
	for {
		p.dropClaimedNodeLabelsLocked(labels)
		if len(labels) == 0 {
			p.nodeLabelMu.Unlock()
			return nil
		}
		waited, err := p.waitForNodeLabelPatchesLocked(ctx, labels)
		if err != nil {
			p.nodeLabelMu.Unlock()
			return err
		}
		if !waited {
			break
		}
	}
	done := p.markNodeLabelPatchLocked(labels)
	p.nodeLabelMu.Unlock()
	defer done()
	return remove(ctx, labels)
}

// boundedNodeLabelRemoval removes labels within nodeLabelPatchTimeout.
func boundedNodeLabelRemoval(nodeLabels node.LabelReader) func(context.Context, map[string]string) error {
	return func(ctx context.Context, labels map[string]string) error {
		ctx, cancel := context.WithTimeout(ctx, nodeLabelPatchTimeout)
		defer cancel()
		return nodeLabels.RemoveLabelWithContext(ctx, labels)
	}
}

// controlPlaneLabelOwner owns the claim of the control-plane node label.
const controlPlaneLabelOwner = types.UID("kube-vip.io/control-plane")

// ControlPlaneNodeLabeler returns the node labeler of the control plane. Its
// labels are claimed while the control plane leads, so the node label
// reconcile keeps them until they are released.
func (p *Processor) ControlPlaneNodeLabeler() node.Labeler {
	return &controlPlaneNodeLabeler{processor: p}
}

type controlPlaneNodeLabeler struct {
	processor *Processor
}

// AddLabel keeps the claim when the patch fails, as the control plane leads.
func (l *controlPlaneNodeLabeler) AddLabel(labels map[string]string) error {
	added, err := l.processor.claimNodeLabels(context.Background(), controlPlaneLabelOwner, labels)
	if err != nil {
		return err
	}
	defer added()
	return l.processor.nodeLabelManager.AddLabel(labels)
}

func (l *controlPlaneNodeLabeler) RemoveLabel(labels map[string]string) error {
	l.processor.releaseNodeLabels(controlPlaneLabelOwner)
	return l.processor.removeUnclaimedNodeLabels(context.Background(), labels,
		func(_ context.Context, labels map[string]string) error {
			return l.processor.nodeLabelManager.RemoveLabel(labels)
		})
}

func (p *Processor) isStaleServiceLabel(services map[types.NamespacedName]*v1.Service, namespace, name string) bool {
	if p.config.ServiceNamespace != v1.NamespaceAll && namespace != p.config.ServiceNamespace {
		return false
	}
	svc := services[types.NamespacedName{Namespace: namespace, Name: name}]
	if svc == nil {
		return true
	}
	// Claimed labels were dropped before, so the label is stale unless it
	// belongs to another kube-vip deployment.
	foreign := svc.Spec.Type == v1.ServiceTypeLoadBalancer && p.lbClassFilter != nil && p.lbClassFilter(svc, p.config)
	return !foreign
}

// RecoverNodeLabels removes labels that an earlier kube-vip process left on
// this node, e.g. after it was killed. It must run before this process adds
// labels. As in RecoverAddresses, a label is kept only while this node owns it
// according to the Lease holders, so labels of Services led by other nodes or
// of deleted Services do not survive a restart.
func (p *Processor) RecoverNodeLabels(ctx context.Context, nodeLabels node.LabelReader) error {
	if p == nil || p.config == nil || !p.config.EnableNodeLabeling || nodeLabels == nil || p.clientSet == nil {
		return nil
	}
	labels, err := nodeLabels.Labels(ctx, "")
	if err != nil {
		return err
	}
	var services map[types.NamespacedName]*v1.Service
	var errs []error
	if p.config.EnableServices {
		// Without the Services, only the control-plane label is checked.
		if services, err = p.listServices(ctx); err != nil {
			errs = append(errs, fmt.Errorf("list Services for node label recovery: %w", err))
		}
	}
	prefix := kubevip.ServiceProvided + "/"
	holders := make(map[string]string)
	stale := map[string]string{}
	for key, value := range labels {
		var retain bool
		var err error
		switch {
		case services != nil && strings.HasPrefix(key, prefix):
			retain, err = p.serviceLabelRetained(ctx, strings.TrimPrefix(key, prefix), services, holders)
		case p.config.EnableControlPlane && key == kubevip.HasIP:
			retain, err = p.controlPlaneLabelRetained(ctx, holders)
		default:
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("label %q: %w", key, err))
			continue
		}
		if !retain {
			stale[key] = value
		}
	}
	if len(stale) > 0 {
		log.Info("removing node labels left by a previous kube-vip process", "labels", stale)
		if err := p.removeUnclaimedNodeLabels(ctx, stale, boundedNodeLabelRemoval(nodeLabels)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// serviceLabelRetained reports whether the label of the Service named by
// "<name>.<namespace>" still belongs to this node, looking the Service up in
// services. Labels of Services outside this instance's scope belong to another
// kube-vip deployment and are kept.
func (p *Processor) serviceLabelRetained(ctx context.Context, serviceKey string, services map[types.NamespacedName]*v1.Service,
	holders map[string]string) (bool, error) {
	name, namespace, ok := strings.Cut(serviceKey, ".")
	if !ok || name == "" || namespace == "" {
		return true, nil
	}
	if p.config.ServiceNamespace != v1.NamespaceAll && namespace != p.config.ServiceNamespace {
		return true, nil
	}
	svc := services[types.NamespacedName{Namespace: namespace, Name: name}]
	if svc == nil {
		return false, nil
	}
	classFilter := p.lbClassFilter
	if classFilter == nil {
		classFilter = lbClassFilter
	}
	if svc.Spec.Type == v1.ServiceTypeLoadBalancer && classFilter(svc, p.config) {
		return true, nil
	}
	if !p.serviceOwnsRecoverableVIP(svc) {
		return false, nil
	}
	return p.serviceAddressRetained(ctx, svc, holders)
}

// controlPlaneLabelRetained reports whether this node holds the control-plane
// Lease. Only a leader-elected control plane adds the label.
func (p *Processor) controlPlaneLabelRetained(ctx context.Context, holders map[string]string) (bool, error) {
	if p.config.LeaderElectionType == "etcd" {
		return true, nil
	}
	if !p.config.EnableLeaderElection {
		return false, nil
	}
	namespace, name := lease.NamespaceName(p.config.LeaseName, p.config)
	return p.isLocalLeaseHolder(ctx, lease.NewID(p.config.LeaderElectionType, namespace, name), holders)
}
