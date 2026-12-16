package services

import (
	"context"
	log "log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationinformers "k8s.io/client-go/informers/coordination/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// Service Lease placement.
//
// With per-service election every candidate node asks for a new Lease at once and the node
// with the fastest write path to the API server takes nearly all of them. With placement on,
// every instance keeps a member Lease that lists the Service Leases it campaigns for and the
// ones it leads. The member with the lowest node name is the placer: for every Lease that
// nobody leads it picks the candidate leading the fewest, and publishes these targets in its
// own member Lease. Only the target may take a Lease. One instance decides, so the decisions
// build on each other however late the others see them.
//
// A Lease that somebody leads is never moved. Placement fails open: any candidate may take a
// Lease that has been free for a lease duration, and any Lease when it cannot see its own
// member Lease.

const (
	placementMemberPrefix = "kubevip-member-"
	placementMemberLabel  = "kube-vip.io/placement-member"
	// placementCampaigning and placementLeading list Lease keys (namespace/name), comma separated.
	placementCampaigning = "kube-vip.io/placement-campaigning"
	placementLeading     = "kube-vip.io/placement-leading"
	// placementTargetsAnnotation lists key=node pairs, comma separated. Only the placer's count.
	placementTargetsAnnotation = "kube-vip.io/placement-targets"
	// placementSettle is long enough for the instances that become candidates on the same
	// endpoint event to publish it before the placer chooses among them.
	placementSettle = 500 * time.Millisecond
	// placementAnyCandidate is the target of a Lease the placer gave up on.
	placementAnyCandidate = "*"
)

type placementConfig struct {
	node          string
	member        string // name of this instance's member Lease
	namespace     string // where the member Leases live
	leaseDuration time.Duration
	settle        time.Duration
}

func placementConfigFor(c *kubevip.Config) placementConfig {
	cfg := placementConfig{node: c.NodeName, member: placementMemberPrefix + c.NodeName, namespace: c.Namespace,
		leaseDuration: time.Duration(c.LeaseDuration) * time.Second, settle: placementSettle}
	if c.InstanceName != "" {
		// An instance name may hold upper case and '_', a Lease name may not.
		instance := strings.ReplaceAll(strings.ToLower(c.InstanceName), "_", "-")
		cfg.member = placementMemberPrefix + instance + "-" + c.NodeName
	}
	if cfg.namespace == "" {
		cfg.namespace = metav1.NamespaceSystem
	}
	if cfg.leaseDuration <= 0 {
		cfg.leaseDuration = 15 * time.Second
	}
	return cfg
}

// placementMember is what one instance published in its member Lease.
type placementMember struct {
	node        string
	campaigning []string
	leading     []string
	targets     map[string]string
}

type placementAssignment struct {
	node string
	at   time.Time
}

// placer hands free Leases to candidates. It remembers what it handed out, so a Lease counts
// toward its target's load from the moment it is assigned, not from when the target reports it.
type placer struct {
	settle  time.Duration
	timeout time.Duration
	seen    map[string]time.Time           // Lease key -> first time it had a candidate
	pending map[string]placementAssignment // assigned, not yet reported as led
	parked  map[string]bool                // target did not take it in time: open to any candidate
}

func newPlacer(settle, timeout time.Duration) *placer {
	return &placer{settle: settle, timeout: timeout, seen: map[string]time.Time{},
		pending: map[string]placementAssignment{}, parked: map[string]bool{}}
}

// assign returns the target of every free Lease. Free Leases are handed out in name order, each
// to its candidate with the fewest Leases led or pending; ties go to the lower node name. A Lease
// its target did not take is opened to any candidate: an instance without placement may hold
// it, and when that instance goes the Lease must not wait for a target.
func (p *placer) assign(now time.Time, members []placementMember) map[string]string {
	load := map[string]int{}
	led := map[string]bool{}
	candidates := map[string][]string{}
	for _, m := range members {
		load[m.node] += len(m.leading)
		for _, key := range m.leading {
			led[key] = true
		}
		for _, key := range m.campaigning {
			if !slices.Contains(candidates[key], m.node) {
				candidates[key] = append(candidates[key], m.node)
			}
		}
	}
	for key := range p.seen {
		if len(candidates[key]) == 0 {
			delete(p.seen, key)
		}
	}
	for key := range p.parked {
		if led[key] || len(candidates[key]) == 0 {
			delete(p.parked, key)
		}
	}
	for key, a := range p.pending {
		switch {
		case led[key] || !slices.Contains(candidates[key], a.node):
			delete(p.pending, key)
		case now.Sub(a.at) >= p.timeout:
			// Held by an instance that is not a member, or the target cannot take it.
			delete(p.pending, key)
			p.parked[key] = true
		default:
			load[a.node]++
		}
	}
	free := make([]string, 0, len(candidates))
	for key := range candidates {
		if _, ok := p.seen[key]; !ok {
			p.seen[key] = now
		}
		if _, pending := p.pending[key]; !led[key] && !pending && !p.parked[key] && now.Sub(p.seen[key]) >= p.settle {
			free = append(free, key)
		}
	}
	slices.Sort(free)
	for _, key := range free {
		target := ""
		for _, node := range candidates[key] {
			if target == "" || load[node] < load[target] || (load[node] == load[target] && node < target) {
				target = node
			}
		}
		p.pending[key] = placementAssignment{node: target, at: now}
		load[target]++
	}
	targets := make(map[string]string, len(p.pending)+len(p.parked))
	for key, a := range p.pending {
		targets[key] = a.node
	}
	for key := range p.parked {
		targets[key] = placementAnyCandidate
	}
	return targets
}

type memberObservation struct {
	member   placementMember
	version  string
	at       time.Time // when this instance saw the member Lease change, as client-go counts expiry
	duration time.Duration
}

type placementView struct {
	cfg     placementConfig
	client  kubernetes.Interface
	members cache.SharedIndexInformer
	now     func() time.Time
	started time.Time
	cancel  context.CancelFunc
	stopped atomic.Bool
	wg      sync.WaitGroup
	dirty   chan struct{}

	mu          sync.Mutex
	current     map[string]*placementCampaign
	campaigning map[string]time.Time // Lease key -> when the candidacy was published (zero: not yet)
	leading     map[string]bool
	observed    map[string]memberObservation // member Lease name -> last change seen
	free        map[string]time.Time         // Lease key -> since when this instance waits for its target
	selfSeen    time.Time                    // last time this instance's own member Lease was seen fresh
	placer      *placer                      // set while this instance is the placer
	targets     map[string]string            // what this instance decided as the placer
}

func newPlacementView(client kubernetes.Interface, cfg placementConfig) *placementView {
	ctx, cancel := context.WithCancel(context.Background())
	v := &placementView{cfg: cfg, client: client, now: time.Now, cancel: cancel, dirty: make(chan struct{}, 1),
		current: map[string]*placementCampaign{}, campaigning: map[string]time.Time{}, leading: map[string]bool{}, observed: map[string]memberObservation{},
		free: map[string]time.Time{}}
	v.started = v.now()
	v.members = coordinationinformers.NewFilteredLeaseInformer(client, cfg.namespace, 0, cache.Indexers{},
		func(o *metav1.ListOptions) { o.LabelSelector = placementMemberLabel + "=true" })
	_, _ = v.members.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: v.record, UpdateFunc: func(_, obj any) { v.record(obj) }, DeleteFunc: v.forget,
	})
	v.wg.Go(func() { v.members.Run(ctx.Done()) })
	v.wg.Go(func() { v.publishLoop(ctx) })
	v.wg.Go(func() { v.placeLoop(ctx) })
	return v
}

// stop ends the view and clears the holder of the member Lease, so nothing is placed on this node.
func (v *placementView) stop() {
	v.stopped.Store(true)
	v.cancel()
	v.wg.Wait()
}

func (v *placementView) record(obj any) {
	l, ok := obj.(*coordinationv1.Lease)
	if !ok || l.Labels[placementMemberLabel] != "true" {
		return
	}
	o := memberObservation{duration: v.cfg.leaseDuration}
	if l.Spec.HolderIdentity != nil {
		o.member.node = *l.Spec.HolderIdentity
	}
	if l.Spec.LeaseDurationSeconds != nil && *l.Spec.LeaseDurationSeconds > 0 {
		o.duration = time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
	}
	o.member.campaigning = splitLeaseKeys(l.Annotations[placementCampaigning])
	o.member.leading = splitLeaseKeys(l.Annotations[placementLeading])
	o.member.targets = map[string]string{}
	for _, pair := range splitLeaseKeys(l.Annotations[placementTargetsAnnotation]) {
		if key, node, ok := strings.Cut(pair, "="); ok {
			o.member.targets[key] = node
		}
	}
	renewed := ""
	if l.Spec.RenewTime != nil {
		renewed = l.Spec.RenewTime.UTC().Format(time.RFC3339Nano)
	}
	// Like client-go, a Lease counts as renewed when what its holder wrote changes, judged by
	// this node's clock.
	o.version = strings.Join([]string{o.member.node, renewed, l.Annotations[placementCampaigning],
		l.Annotations[placementLeading], l.Annotations[placementTargetsAnnotation]}, "|")
	v.mu.Lock()
	defer v.mu.Unlock()
	if old, seen := v.observed[l.Name]; !seen || old.version != o.version {
		o.at = v.now()
		v.observed[l.Name] = o
	}
}

func (v *placementView) forget(obj any) {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	if l, ok := obj.(*coordinationv1.Lease); ok {
		v.mu.Lock()
		delete(v.observed, l.Name)
		v.mu.Unlock()
	}
}

func splitLeaseKeys(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// placementCampaign is one run of the election for a Lease on this instance. A Lease can have a
// new campaign before the previous one has finished releasing, so what a campaign reports only
// counts while it is the current one for its Lease.
type placementCampaign struct {
	view *placementView
	key  string
}

// campaign announces that this instance campaigns for a Lease.
func (v *placementView) campaign(key string) *placementCampaign {
	c := &placementCampaign{view: v, key: key}
	v.mu.Lock()
	v.current[key] = c
	if _, announced := v.campaigning[key]; !announced {
		v.campaigning[key] = time.Time{}
	}
	delete(v.leading, key)
	delete(v.free, key)
	v.mu.Unlock()
	v.markDirty()
	return c
}

// withdraw ends the candidacy, unless a newer campaign for the Lease has taken over.
func (c *placementCampaign) withdraw() {
	v := c.view
	v.mu.Lock()
	if v.current[c.key] != c {
		v.mu.Unlock()
		return
	}
	delete(v.current, c.key)
	delete(v.campaigning, c.key)
	delete(v.leading, c.key)
	delete(v.free, c.key)
	v.mu.Unlock()
	v.markDirty()
}

// setLeading reports whether this campaign leads its Lease. client-go calls OnStartedLeading
// in its own goroutine, so it can arrive after the campaign has ended: then it is ignored.
func (c *placementCampaign) setLeading(leading bool) {
	v := c.view
	v.mu.Lock()
	if v.current[c.key] != c {
		v.mu.Unlock()
		return
	}
	if leading {
		v.leading[c.key] = true
	} else {
		delete(v.leading, c.key)
	}
	v.mu.Unlock()
	v.markDirty()
}

func (v *placementView) markDirty() {
	select {
	case v.dirty <- struct{}{}:
	default:
	}
}

// membersLocked returns the members whose Lease is fresh, with this instance described by what
// it knows rather than by what it last published, and whether this instance is among them.
func (v *placementView) membersLocked(now time.Time) (members []placementMember, self bool) {
	for name, o := range v.observed {
		if o.member.node == "" || !now.Before(o.at.Add(o.duration)) {
			continue
		}
		if name == v.cfg.member {
			self = true
			continue
		}
		members = append(members, o.member)
	}
	if self {
		v.selfSeen = now
		own := placementMember{node: v.cfg.node, targets: v.targets}
		for key, published := range v.campaigning {
			if !published.IsZero() {
				own.campaigning = append(own.campaigning, key)
			}
		}
		own.leading = slices.Collect(maps.Keys(v.leading))
		members = append(members, own)
	}
	return members, self
}

// placerOf returns the member that decides: the one with the lowest node name.
func placerOf(members []placementMember) (placer placementMember, ok bool) {
	for _, m := range members {
		if !ok || m.node < placer.node {
			placer, ok = m, true
		}
	}
	return placer, ok
}

// placeLoop assigns targets while this instance is the placer.
func (v *placementView) placeLoop(ctx context.Context) {
	ticker := time.NewTicker(v.cfg.settle / 10)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now := v.now()
		v.mu.Lock()
		members, self := v.membersLocked(now)
		// The fallback counts from when a Lease was last seen without a leader. The elector
		// does not ask while the Lease is held, so this cannot be left to allow.
		for _, m := range members {
			for _, key := range m.leading {
				delete(v.free, key)
			}
		}
		chosen, ok := placerOf(members)
		var targets map[string]string
		if self && ok && chosen.node == v.cfg.node && v.members.HasSynced() {
			if v.placer == nil {
				log.Info("(svcs) this instance now places Service Leases", "node", v.cfg.node)
				v.placer = newPlacer(v.cfg.settle, v.cfg.leaseDuration)
			}
			targets = v.placer.assign(now, members)
		} else {
			v.placer = nil
		}
		changed := !maps.Equal(targets, v.targets)
		v.targets = targets
		v.mu.Unlock()
		if changed {
			v.markDirty()
		}
	}
}

// decision is what this instance currently knows about one Lease it campaigns for.
type placementDecision struct {
	open   bool   // the view cannot be trusted: behave as without placement
	target string // node the placer assigned it to
	led    bool   // a member leads it
}

func (v *placementView) decideLocked(now time.Time, key string) (d placementDecision, trusted bool) {
	members, self := v.membersLocked(now)
	if !v.members.HasSynced() || !self {
		// Without its own member Lease this instance is not counted in. Stay out for a lease
		// duration, then campaign as without placement.
		last := v.selfSeen
		if last.IsZero() {
			last = v.started
		}
		return placementDecision{open: now.Sub(last) >= v.cfg.leaseDuration}, false
	}
	for _, m := range members {
		if slices.Contains(m.leading, key) {
			d.led = true
		}
	}
	if chosen, ok := placerOf(members); ok {
		d.target = chosen.targets[key]
	}
	return d, true
}

// waitPlaced blocks until this instance's first attempt at a Lease can be decided: it has a
// target, somebody leads it, or the view fails open. A new Service then gets its address as soon
// as it is placed instead of a retry period later. It reports false when ctx ended first.
func (v *placementView) waitPlaced(ctx context.Context, key string) bool {
	ticker := time.NewTicker(v.cfg.settle / 10)
	defer ticker.Stop()
	start := v.now()
	for {
		now := v.now()
		v.mu.Lock()
		d, _ := v.decideLocked(now, key)
		v.mu.Unlock()
		if d.open || d.led || d.target != "" || now.Sub(start) >= v.cfg.leaseDuration {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// allow is the acquire gate for one Service Lease.
func (v *placementView) allow(key string) bool {
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	d, trusted := v.decideLocked(now, key)
	if !trusted {
		return d.open
	}
	if published, campaigning := v.campaigning[key]; !campaigning || published.IsZero() {
		return false
	}
	if d.led {
		// If that is no longer true the Lease is still held, and the placer will hand it out.
		delete(v.free, key)
		return false
	}
	if d.target == v.cfg.node || d.target == placementAnyCandidate {
		return true
	}
	since, waiting := v.free[key]
	if !waiting {
		v.free[key] = now
		return false
	}
	if now.Sub(since) >= v.cfg.leaseDuration {
		log.Debug("(svcs) Lease not taken by a placement target, any candidate may", "lease", key, "target", d.target)
		return true
	}
	return false
}

// publishLoop keeps this instance's member Lease fresh and current.
func (v *placementView) publishLoop(ctx context.Context) {
	failing := false
	publish := func() {
		err := v.publish(ctx)
		switch {
		case err != nil && ctx.Err() == nil && !failing:
			log.Warn("(svcs) placement member Lease not written", "lease", v.cfg.member, "err", err)
			failing = true
		case err == nil && failing:
			log.Info("(svcs) placement member Lease written again", "lease", v.cfg.member)
			failing = false
		}
	}
	publish()
	ticker := time.NewTicker(v.cfg.leaseDuration / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Leave at once on shutdown so nothing is placed on this node in the meantime.
			stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := v.write(stopCtx, "", nil, nil, nil); err != nil && !apierrors.IsNotFound(err) {
				log.Warn("(svcs) placement member Lease not released on shutdown", "lease", v.cfg.member, "err", err)
			}
			cancel()
			return
		case <-v.dirty:
			publish()
		case <-ticker.C:
			publish()
		}
	}
}

func (v *placementView) publish(ctx context.Context) error {
	v.mu.Lock()
	campaigning := slices.Sorted(maps.Keys(v.campaigning))
	leading := slices.Sorted(maps.Keys(v.leading))
	targets := make([]string, 0, len(v.targets))
	for key, node := range v.targets {
		targets = append(targets, key+"="+node)
	}
	v.mu.Unlock()
	slices.Sort(targets)
	if err := v.write(ctx, v.cfg.node, campaigning, leading, targets); err != nil {
		return err
	}
	now := v.now()
	v.mu.Lock()
	for _, key := range campaigning {
		if published, ok := v.campaigning[key]; ok && published.IsZero() {
			v.campaigning[key] = now
		}
	}
	v.mu.Unlock()
	return nil
}

// write creates or updates the member Lease. An empty holder releases it.
func (v *placementView) write(ctx context.Context, holder string, campaigning, leading, targets []string) error {
	leases := v.client.CoordinationV1().Leases(v.cfg.namespace)
	now := metav1.NewMicroTime(v.now())
	seconds := int32(15)
	if s := v.cfg.leaseDuration / time.Second; s >= 1 && s <= math.MaxInt32 {
		seconds = int32(s)
	}
	l, err := leases.Get(ctx, v.cfg.member, metav1.GetOptions{})
	create := apierrors.IsNotFound(err)
	switch {
	case create && holder == "":
		return nil
	case create:
		l = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: v.cfg.member, Namespace: v.cfg.namespace},
			Spec: coordinationv1.LeaseSpec{AcquireTime: &now}}
	case err != nil:
		return err
	}
	if l.Labels == nil {
		l.Labels = map[string]string{}
	}
	if l.Annotations == nil {
		l.Annotations = map[string]string{}
	}
	l.Labels[placementMemberLabel] = "true"
	l.Annotations[placementCampaigning] = strings.Join(campaigning, ",")
	l.Annotations[placementLeading] = strings.Join(leading, ",")
	l.Annotations[placementTargetsAnnotation] = strings.Join(targets, ",")
	l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds, l.Spec.RenewTime = &holder, &seconds, &now
	if create {
		_, err = leases.Create(ctx, l, metav1.CreateOptions{})
	} else {
		_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
	}
	return err
}

// placementView returns the view when placement applies to this instance, starting it on first use.
func (p *Processor) placementView() *placementView {
	if !p.config.EnableServicesElectionPlacement {
		return nil
	}
	p.placementOnce.Do(func() {
		switch {
		case !p.config.EnableServicesElection && !p.config.PerServiceElectionOnDemand:
			log.Warn("(svcs) Service Lease placement needs per-service election, ignoring it")
		case p.config.LeaderElectionType != "" && p.config.LeaderElectionType != "kubernetes":
			log.Warn("(svcs) Service Lease placement needs Kubernetes leader election, ignoring it",
				"leaderElectionType", p.config.LeaderElectionType)
		case p.clientSet == nil:
			log.Warn("(svcs) Service Lease placement needs a Kubernetes client, ignoring it")
		default:
			p.placement = newPlacementView(p.clientSet, placementConfigFor(p.config))
		}
	})
	if p.placement == nil || p.placement.stopped.Load() {
		return nil
	}
	return p.placement
}

func (p *Processor) stopPlacement() {
	if !p.config.EnableServicesElectionPlacement {
		return
	}
	// After this no view is started any more.
	p.placementOnce.Do(func() {})
	if p.placement != nil {
		p.placement.stop()
	}
}
