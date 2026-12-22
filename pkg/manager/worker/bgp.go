package worker

import (
	"context"
	"fmt"
	log "log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/kube-vip/kube-vip/pkg/arp"
	"github.com/kube-vip/kube-vip/pkg/bgp"
	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/kube-vip/kube-vip/pkg/networkinterface"
	"github.com/kube-vip/kube-vip/pkg/node"
	"github.com/kube-vip/kube-vip/pkg/route"
	"github.com/kube-vip/kube-vip/pkg/services"
	api "github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/kubernetes"
)

type BGP struct {
	Common
	bgpServer *bgp.Server
}

func NewBGP(arpMgr *arp.Manager, intfMgr *networkinterface.Manager,
	config *kubevip.Config, closing *atomic.Bool, killFunc func(),
	svcProcessor *services.Processor, mutex *sync.Mutex, clientSet *kubernetes.Clientset,
	bgpServer *bgp.Server, electionMgr *election.Manager, leaseMgr *lease.Manager,
	routeMgr *route.Manager, nodeLabelMgr node.Labeler) *BGP {
	return &BGP{
		Common: *newCommon(arpMgr, intfMgr, config, closing, killFunc,
			svcProcessor, mutex, clientSet, electionMgr, leaseMgr, routeMgr,
			nodeLabelMgr),
		bgpServer: bgpServer,
	}
}

func (b *BGP) Configure(ctx context.Context, _ *sync.WaitGroup) error {
	var err error
	if b.bgpServer == nil {
		b.bgpServer, err = bgp.NewBGPServer(b.config.BGPConfig, log.Level(b.config.Logging))
		if err != nil {
			return fmt.Errorf("creating BGP server: %w", err)
		}
	}

	log.Info("Starting the BGP server to advertise VIP routes to BGP peers")
	if err := b.bgpServer.Start(ctx, func(p *apiutil.WatchEventMessage_PeerEvent) {
		if p.Type != apiutil.PEER_EVENT_STATE {
			return
		}

		observeBGPPeerState(p, b.bgpServer.PeerPort(p.Peer.State.NeighborAddress))
	}); err != nil {
		return fmt.Errorf("starting BGP server: %w", err)
	}

	return nil
}

// observeBGPPeerState labels the session with the peer's configured port, so
// that reconnects do not create new series.
func observeBGPPeerState(p *apiutil.WatchEventMessage_PeerEvent, port uint32) {
	peerDescription := net.JoinHostPort(p.Peer.State.NeighborAddress.String(), strconv.FormatUint(uint64(port), 10))
	for stateName, stateValue := range api.PeerState_SessionState_value {
		metricValue := 0.0
		if int(p.Peer.State.SessionState) == int(stateValue)-1 {
			metricValue = 1
		}
		metrics.BGPSessionInfoGauge.With(prometheus.Labels{
			"state": stateName,
			"peer":  peerDescription,
		}).Set(metricValue)
	}
}

func (b *BGP) Cleanup() {
	// Defer a function to check if the bgpServer has been created and if so attempt to close it
	if b.bgpServer != nil {
		b.bgpServer.Close()
	}
}

func (b *BGP) StartControlPlane(ctx context.Context, electionManager *election.Manager) {
	var err error
	if b.config.EnableLeaderElection {
		err = b.cpCluster.StartCluster(ctx, b.config, electionManager, b.bgpServer, b.leaseMgr, b.killFunc)
	} else {
		err = b.cpCluster.StartVipService(ctx, b.config, electionManager, b.bgpServer, b.killFunc)
	}
	if err != nil {
		log.Error("Control Plane", "err", err)
		// Trigger the shutdown of this manager instance
		b.killFunc()
	}
}

func (b *BGP) ConfigureServices() {
	// No configuration required
}

func (b *BGP) StartServices(ctx context.Context) error {
	if b.config.EnableServicesElection {
		if err := b.PerServiceLeader(ctx, false); err != nil {
			return err
		}
	} else if b.config.EnableLeaderElection {
		log.Warn("leader election is enabled, only the elected leader will advertise service VIPs; unset enable_leader_election to keep advertising from every node (ECMP)",
			"lease", b.config.ServicesLeaseName)
		b.GlobalLeader(ctx, b.config.ServicesLeaseName)
	} else {
		if err := b.ServicesNoLeader(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (b *BGP) Name() string {
	return "BGP"
}
