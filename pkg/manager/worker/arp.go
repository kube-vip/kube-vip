package worker

import (
	"context"
	log "log/slog"
	"sync"
	"sync/atomic"

	"github.com/kube-vip/kube-vip/pkg/arp"
	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/networkinterface"
	"github.com/kube-vip/kube-vip/pkg/node"
	"github.com/kube-vip/kube-vip/pkg/route"
	"github.com/kube-vip/kube-vip/pkg/services"
	"k8s.io/client-go/kubernetes"
)

type ARP struct {
	Common
}

func NewARP(arpMgr *arp.Manager, intfMgr *networkinterface.Manager,
	config *kubevip.Config, closing *atomic.Bool, killFunc func(),
	svcProcessor *services.Processor, mutex *sync.Mutex, clientSet *kubernetes.Clientset,
	electionMgr *election.Manager, leaseMgr *lease.Manager, routeMgr *route.Manager,
	nodeLabelMgr node.Labeler,
) *ARP {
	return &ARP{
		Common: *newCommon(arpMgr, intfMgr, config, closing, killFunc,
			svcProcessor, mutex, clientSet, electionMgr, leaseMgr, routeMgr,
			nodeLabelMgr),
	}
}

func (a *ARP) Configure(ctx context.Context, wg *sync.WaitGroup) error {
	log.Info("Start ARP/NDP advertisement Global")
	wg.Go(func() {
		a.arpMgr.StartAdvertisement(ctx, a.killFunc)
	})
	return nil
}

func (a *ARP) StartControlPlane(ctx context.Context, electionManager *election.Manager) {
	err := a.cpCluster.StartCluster(ctx, a.config, electionManager, nil, a.leaseMgr, a.killFunc)
	if err != nil {
		log.Error("starting control plane", "err", err)
	}

	// Trigger the shutdown of this manager instance
	a.killFunc()
}

func (a *ARP) ConfigureServices() {
}

func (a *ARP) StartServices(ctx context.Context) error {
	// Start a services watcher (all kube-vip pods will watch services), upon a new service
	// a lock based upon that service is created that they will all leaderElection on
	if a.config.EnableServicesElection {
		if err := a.PerServiceLeader(ctx, false); err != nil {
			return err
		}
	} else {
		a.GlobalLeader(ctx, a.config.ServicesLeaseName, true)
	}
	return nil
}

func (a *ARP) Name() string {
	return "ARP"
}
