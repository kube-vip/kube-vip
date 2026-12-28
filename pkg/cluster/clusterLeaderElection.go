package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kube-vip/kube-vip/pkg/backend"
	"github.com/kube-vip/kube-vip/pkg/bgp"
	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/kube-vip/kube-vip/pkg/vip"

	log "log/slog"
)

// StartCluster - Begins a running instance of the Leader Election cluster
func (cluster *Cluster) StartCluster(ctx context.Context, c *kubevip.Config,
	em *election.Manager, bgpServer *bgp.Server, leaseMgr *lease.Manager, killFunc func()) error {

	ns, leaseName := lease.NamespaceName(c.LeaseName, c)

	leaseID := lease.NewID(c.LeaderElectionType, ns, leaseName)

	log.Info("cluster membership", "namespace", leaseID.Namespace(), "lock", leaseID.Name(), "id", c.NodeName)

	objectName := lease.ObjectName(leaseID, "cp")
	controlPlaneVIPs := ControlPlaneElectionVIPs(c)
	objLease, _ := leaseMgr.Acquire(context.Background(), leaseID, objectName,
		lease.StaticVIPProvider(controlPlaneVIPs))
	defer leaseMgr.Delete(leaseID, objectName, objLease)

	wg := sync.WaitGroup{}
	defer wg.Wait()

	electionCtx, cancelElection := objLease.NewElectionContext(ctx)
	defer cancelElection()

	stop := cluster.StopChannel()
	wg.Go(func() {
		select {
		case <-stop:
			cancelElection()
		case <-electionCtx.Done():
		}
	})

	// (attempt to) Remove the virtual IP, in case it already exists

	for i := range cluster.Network {
		deleted, err := cluster.Network[i].DeleteIP()
		if err != nil {
			log.Error("could not delete virtualIP", "err", err)
		}
		if deleted {
			log.Info("deleted address", "IP", cluster.Network[i].IP(), "interface", cluster.Network[i].Interface())
		}
	}

	var electionSession *lease.ElectionSession
	for {
		participation := objLease.JoinElection()
		if !participation.RunsCampaign() {
			log.Debug("this election was already done, shared lease", "lease", leaseName)
			if !participation.Session.WaitForLeader(electionCtx) {
				if electionCtx.Err() != nil {
					return nil
				}
				// The runner that owned this shared lease's election ended it
				// without ever being elected; take over the campaign ourselves
				// instead of leaving the lease without an active runner.
				continue
			}

			leaderCtx, cancelLeader := context.WithCancel(electionCtx)
			leaderWG := sync.WaitGroup{}
			leaderWG.Go(func() {
				cluster.OnStartedLeading(leaderCtx, c, em, bgpServer, killFunc)
			})

			if c.EnableARP && c.EnableControlPlane && c.ControlPlaneHealthCheck.Address != "" {
				leaderWG.Go(func() {
					startARPHealthCheck(leaderCtx, c, cluster, cancelElection)
				})
			}

			log.Debug("cluster waiting for shared election to finish", "lease", leaseName)
			participation.Session.WaitForEnd(electionCtx)
			cancelLeader()
			leaderWG.Wait()

			cluster.OnStoppedLeading(ctx, c, bgpServer)

			return nil
		}
		electionSession = participation.Session
		break
	}
	defer electionSession.Stopped()

	run := &election.RunConfig{
		Config:           c,
		LeaseID:          leaseID,
		LeaseAnnotations: c.LeaseAnnotations,
		VIPs:             controlPlaneVIPs,
		VIPsProvider:     objLease.OwnedVIPs,
		Mgr:              em,
		OnStartedLeading: func(ctx context.Context) {
			if !electionSession.Started() {
				return
			}
			if c.EnableARP && c.EnableControlPlane && c.ControlPlaneHealthCheck.Address != "" {
				leaderWG := sync.WaitGroup{}
				defer leaderWG.Wait()

				leaderWG.Go(func() {
					startARPHealthCheck(ctx, c, cluster, cancelElection)
				})
			}

			cluster.OnStartedLeading(ctx, c, em, bgpServer, killFunc)
		},
		OnStoppedLeading: func() {
			if !electionSession.IsCurrent() {
				return
			}
			cluster.OnStoppedLeading(ctx, c, bgpServer)
		},
		OnNewLeader: func(identity string) {
			cluster.OnNewLeader(identity, c)
		},
	}

	if err := election.RunOrDie(electionCtx, run, c); err != nil {
		cluster.Stop()
		return fmt.Errorf("leaderelection failed: %w", err)
	}

	return nil
}

func startARPHealthCheck(ctx context.Context, c *kubevip.Config, cluster *Cluster, cancelElection context.CancelFunc) {
	timing := healthCheckTiming(c, kubevip.DefaultControlPlaneHealthCheckFailureThreshold)
	callbacks, err := arpHealthCheckCallbacks(cancelElection, arpHealthCheckStartLog(c, cluster, timing))
	if err != nil {
		log.Error("Failed to create ARP health check callbacks, health check is not running", "err", err)
		return
	}
	cluster.healthCheckLoop(ctx, c, callbacks, timing)
}

// healthCheckCallbacks holds the callbacks used by healthCheckLoop.
// All except startLog are required.
type healthCheckCallbacks struct {
	onHealthy   func()
	onUnhealthy func(thresholdReached bool) bool
	onExit      func(ctx context.Context)
	onFailure   func()
	startLog    func()
}

func arpHealthCheckStartLog(c *kubevip.Config, cluster *Cluster, timing healthCheckTimingSettings) func() {
	return func() {
		log.Info("Starting ARP health check",
			"address", c.ControlPlaneHealthCheck.Address,
			"period", timing.period,
			"timeout", cluster.healthCheckHTTPClient.Timeout,
			"threshold", timing.threshold,
		)
	}
}

// arpHealthCheckCallbacks returns an error if onFailure is nil: it is the only required callback
// the caller supplies, and without it a failing control plane would never make the ARP leader
// relinquish leadership. The other required callbacks are set here.
func arpHealthCheckCallbacks(onFailure func(), startLog func()) (*healthCheckCallbacks, error) {
	if onFailure == nil {
		return nil, errors.New("onFailure callback is required")
	}

	return &healthCheckCallbacks{
		onHealthy: func() {},
		onUnhealthy: func(thresholdReached bool) bool {
			if thresholdReached {
				log.Warn("ARP control-plane health check threshold reached, relinquishing leadership")
			}

			return thresholdReached
		},
		onExit:    func(ctx context.Context) {},
		onFailure: onFailure,
		startLog:  startLog,
	}, nil
}

// bgpHealthCheckCallbacks announces the VIP route while the control plane is healthy.
// With ControlPlaneHealthCheck.GateVIP it also adds the VIP before announcing and removes it once the route is withdrawn.
// On shutdown it withdraws the route but keeps the VIP.
func bgpHealthCheckCallbacks(ctx context.Context, c *kubevip.Config, bgpServer bgp.BGPManager, network vip.Network, startLog func()) *healthCheckCallbacks {
	routeAnnounced := false
	vipCIDR := network.CIDR()

	return &healthCheckCallbacks{
		onHealthy: func() {
			if !routeAnnounced {
				log.Info("BGP health check passed, announcing route", "cidr", vipCIDR)
				var err error
				// The VIP must be in place before the route attracts traffic to it.
				if c.ControlPlaneHealthCheck.GateVIP {
					var added bool
					// Call AddIP with precheck=false so it always adds the VIP and sets up
					// its firewall rules (nftables or iptables), even when the VIP is
					// already on the interface. With precheck=true, AddIP returns early if
					// the VIP is already there. If a previous attempt added the VIP but
					// failed to set up the firewall rules, the retry would skip them and we
					// would announce the route without them. Both steps are idempotent, so
					// repeating them is safe.
					added, err = network.AddIP(false, false)
					if added {
						log.Info("BGP health check: added VIP", "address", network.IP())
					}
				}
				if err == nil {
					err = bgpServer.AddHost(ctx, vipCIDR, c.NodeName)
				}
				if err != nil {
					log.Error("BGP health check: failed to announce route", "cidr", vipCIDR, "err", err)
				} else {
					routeAnnounced = true
				}
			}
		},
		onUnhealthy: func(thresholdReached bool) bool {
			if thresholdReached && routeAnnounced {
				log.Warn("BGP health check threshold reached, withdrawing route", "cidr", vipCIDR)
				if err := bgpServer.DelHost(ctx, vipCIDR, c.NodeName); err != nil {
					log.Error("BGP health check: failed to withdraw route", "cidr", vipCIDR, "err", err)
				} else {
					routeAnnounced = false
				}
			}
			// If the route is not announced, this is either because we just
			// reached the consecutive failure threshold and we just removed the
			// route or because this is the first check after starting the
			// program. On either case, if the healthcheck failed, we want to
			// remove the VIP. DeleteIP is idempotent.
			if c.ControlPlaneHealthCheck.GateVIP && !routeAnnounced {
				if deleted, err := network.DeleteIP(); err != nil {
					log.Error("BGP health check: failed to remove VIP", "address", network.IP(), "err", err)
				} else if deleted {
					log.Info("BGP health check: removed VIP", "address", network.IP())
				}
			}
			return false
		},
		onExit: func(ctx context.Context) {
			if routeAnnounced {
				log.Info("BGP health check exiting, withdrawing route", "cidr", vipCIDR)
				if err := bgpServer.DelHost(ctx, vipCIDR, c.NodeName); err != nil {
					log.Error("BGP health check: failed to withdraw route", "cidr", vipCIDR, "err", err)
				}
			}
		},
		onFailure: func() {},
		startLog:  startLog,
	}
}

func (cluster *Cluster) healthCheckLoop(ctx context.Context, c *kubevip.Config, callbacks *healthCheckCallbacks, timing healthCheckTimingSettings) {
	if callbacks.startLog != nil {
		callbacks.startLog()
	}

	probe, err := backend.New(&backend.Config{
		Type:    backend.HTTP,
		Address: c.ControlPlaneHealthCheck.Address,
		Client:  cluster.healthCheckHTTPClient,
	})
	if err != nil {
		log.Error("Failed to create health check probe", "err", err)
		if ctx.Err() == nil {
			callbacks.onFailure()
		}
		return
	}

	defer func() {
		exitCtx, exitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer exitCancel()
		callbacks.onExit(exitCtx)
	}()

	consecutiveFailures := 0

	err = backend.Watch(ctx, timing.period, func() error {
		err := probe.Check(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			consecutiveFailures++
			log.Warn("Control-plane health check failed", "address", c.ControlPlaneHealthCheck.Address, "consecutive", consecutiveFailures, "threshold", timing.threshold, "err", err)
			if callbacks.onUnhealthy(consecutiveFailures >= timing.threshold) {
				return errHealthCheckStopRequested
			}
		} else {
			consecutiveFailures = 0
			callbacks.onHealthy()
		}
		return nil
	}, true)

	switch {
	case errors.Is(err, ctx.Err()):
		return
	case ctx.Err() != nil:
		log.Debug("Control-plane health check loop exited due to context cancellation", "err", err)
	case errors.Is(err, errHealthCheckStopRequested):
		callbacks.onFailure()
	default:
		log.Error("Control-plane health check loop exited with error", "err", err)
	}
}

type healthCheckTimingSettings struct {
	period    time.Duration
	threshold int
}

func healthCheckTiming(c *kubevip.Config, defaultThreshold int) healthCheckTimingSettings {
	period := c.ControlPlaneHealthCheck.PeriodSeconds
	if period <= 0 {
		log.Warn("Invalid health check period, using default", "configuredPeriod", period,
			"default", kubevip.DefaultControlPlaneHealthCheckPeriodSeconds)
		period = kubevip.DefaultControlPlaneHealthCheckPeriodSeconds
	}

	threshold := c.ControlPlaneHealthCheck.FailureThreshold

	if threshold <= 0 {
		threshold = defaultThreshold
	}

	if threshold != c.ControlPlaneHealthCheck.FailureThreshold {
		log.Warn("Invalid health check failure threshold, using default", "configuredThreshold", c.ControlPlaneHealthCheck.FailureThreshold,
			"default", defaultThreshold)
	}

	return healthCheckTimingSettings{
		period:    time.Duration(period) * time.Second,
		threshold: threshold,
	}
}

var errHealthCheckStopRequested = errors.New("health check stop requested")

func ControlPlaneElectionVIPs(config *kubevip.Config) []string {
	configured := config.VIP
	if config.Address != "" {
		configured = config.Address
	}
	return vip.Split(configured)
}

func (cluster *Cluster) OnStartedLeading(ctx context.Context, c *kubevip.Config,
	em *election.Manager, bgpServer *bgp.Server, killFunc func()) {
	labels := generateLabelsFromConfig(c.Address, kubevip.HasIP)
	if err := cluster.nodeLabelMgr.AddLabel(labels); err != nil {
		log.Error("error adding label to node", "err", err)
	}
	cluster.labelAdded = true

	// As we're leading lets start the vip service
	err := cluster.StartVipService(ctx, c, em, bgpServer, killFunc)
	if err != nil {
		log.Error("starting VIP service on leader", "err", err)
		killFunc()
	}
}

// OnStoppedLeading releases the VIP before touching the node label, so an
// unreachable API server cannot keep the VIP on this node. Once ctx is done
// kube-vip is exiting and the manager removes the label in its final cleanup.
func (cluster *Cluster) OnStoppedLeading(ctx context.Context, c *kubevip.Config, bgpServer *bgp.Server) {
	log.Info("This node is becoming a follower within the cluster")

	cluster.cleanupVIPs(c)

	if cluster.labelAdded {
		if ctx.Err() == nil {
			labels := generateLabelsFromConfig(c.Address, kubevip.HasIP)
			if err := cluster.nodeLabelMgr.RemoveLabel(labels); err != nil {
				log.Error("error removing label from node", "err", err)
			}
		}
		cluster.labelAdded = false
	}

	log.Error("lost leadership, restarting kube-vip")
}

func (cluster *Cluster) OnNewLeader(identity string, c *kubevip.Config) {
	// we're notified when new leader elected
	log.Info("New leader", "leader", identity)
}

// generateLabelsFromConfig generates the node label for the control plane address(es).
// A dual-stack configuration holds a comma-separated list of addresses, so each address
// is sanitized separately and joined with "_" to produce a valid label value.
func generateLabelsFromConfig(addr, labelKey string) map[string]string {
	addresses := vip.Split(addr)
	sanitized := make([]string, len(addresses))
	for i, a := range addresses {
		sanitized[i] = utils.SanitizeIPForLabel(a)
	}

	return map[string]string{
		labelKey: strings.Join(sanitized, "_"),
	}
}
