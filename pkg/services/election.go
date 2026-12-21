package services

import (
	"context"
	"fmt"
	log "log/slog"
	"sync"
	"time"

	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/servicecontext"
	"github.com/kube-vip/kube-vip/pkg/services/serviceelection"
	v1 "k8s.io/api/core/v1"
)

var (
	_ serviceelection.ServiceState     = (*electionAdapter)(nil)
	_ serviceelection.Datapath         = (*electionAdapter)(nil)
	_ serviceelection.CampaignRunner   = (*electionAdapter)(nil)
	_ serviceelection.RestartScheduler = (*electionAdapter)(nil)
)

type electionAdapter struct {
	processor *Processor
}

// newElectionCoordinatorManager wires the generic election coordinator to the
// Service processor. The coordinator itself does not depend on pkg/services.
func newElectionCoordinatorManager(p *Processor) (*serviceelection.Manager, error) {
	adapter := &electionAdapter{processor: p}
	manager, err := serviceelection.NewManager(&serviceelection.Dependencies{
		Config: p.config, Leases: p.leaseMgr, ElectionManager: p.electionMgr,
		State: adapter, Datapath: adapter, Runner: adapter, Scheduler: adapter,
	})
	if err != nil {
		return nil, fmt.Errorf("create election coordinator manager: %w", err)
	}
	return manager, nil
}

// IsCurrent implements serviceelection.ServiceState.
func (a *electionAdapter) IsCurrent(service *v1.Service, svcCtx *servicecontext.Context,
	readinessGeneration servicecontext.ReadinessGeneration) bool {
	p := a.processor
	p.serviceLock.Lock(service.UID)
	defer func() {
		if err := p.serviceLock.Unlock(service.UID); err != nil {
			log.Error("failed to release service lock", "uid", service.UID, "err", err)
		}
	}()
	currentCtx, err := p.getServiceContext(service.UID)
	if err != nil || currentCtx != svcCtx || svcCtx.Ctx.Err() != nil ||
		!svcCtx.ReadinessGenerationCurrent(readinessGeneration) {
		return false
	}
	return true
}

// Activate implements serviceelection.Datapath.
func (a *electionAdapter) Activate(ctx context.Context, service *v1.Service, svcCtx *servicecontext.Context,
	wg *sync.WaitGroup) error {
	p := a.processor
	return p.activateElectedService(ctx, svcCtx, service, wg)
}

// Cleanup implements serviceelection.Datapath.
func (a *electionAdapter) Cleanup(ctx context.Context, service *v1.Service, svcCtx *servicecontext.Context,
	memberCurrent func() bool) error {
	p := a.processor
	p.serviceLock.Lock(service.UID)
	defer func() {
		if err := p.serviceLock.Unlock(service.UID); err != nil {
			log.Error("failed to release service lock", "uid", service.UID, "err", err)
		}
	}()

	currentSvcCtx, err := p.getServiceContext(service.UID)
	if err != nil {
		return err
	}
	if currentSvcCtx != svcCtx || !memberCurrent() {
		return nil
	}
	return p.deleteCurrentServiceByUID(ctx, service.UID)
}

// RunCampaign implements serviceelection.CampaignRunner.
func (a *electionAdapter) RunCampaign(ctx context.Context, run *election.RunConfig) error {
	if view := a.processor.placementView(); view != nil {
		var withdraw func()
		run, withdraw = placedCampaign(view, run)
		defer withdraw()
		if !view.waitPlaced(ctx, run.LeaseID.NamespacedName()) {
			return nil
		}
	}
	return election.RunOrDie(ctx, run, a.processor.config)
}

// ScheduleRestart implements serviceelection.RestartScheduler.
func (a *electionAdapter) ScheduleRestart(ctx context.Context, delay time.Duration, wg *sync.WaitGroup, restart func()) {
	wg.Go(func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			restart()
		}
	})
}

// placedCampaign returns a copy of run that only takes its Lease as the placement target and
// that tells the view when it leads. withdraw ends the candidacy.
func placedCampaign(view *placementView, run *election.RunConfig) (placed *election.RunConfig, withdraw func()) {
	key := run.LeaseID.NamespacedName()
	campaign := view.campaign(key)
	started, stopped := run.OnStartedLeading, run.OnStoppedLeading
	gated := *run
	gated.Allow = func() bool { return view.allow(key) }
	gated.OnStartedLeading = func(leaderCtx context.Context) {
		campaign.setLeading(true)
		if started != nil {
			started(leaderCtx)
		}
	}
	gated.OnStoppedLeading = func() {
		campaign.setLeading(false)
		if stopped != nil {
			stopped()
		}
	}
	return &gated, campaign.withdraw
}
