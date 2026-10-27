package cluster

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kube-vip/kube-vip/pkg/backend"
	"github.com/kube-vip/kube-vip/pkg/bgp"
	"github.com/kube-vip/kube-vip/pkg/election"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/lease"
	"github.com/kube-vip/kube-vip/pkg/metrics"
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
					cluster.arpHealthCheckLoop(leaderCtx, c, cancelElection)
				})
			}

			log.Debug("cluster waiting for shared election to finish", "lease", leaseName)
			participation.Session.WaitForEnd(electionCtx)
			// Publish the lost leadership before the potentially blocking
			// cleanup so two nodes never report kube_vip_is_leader=1 at once.
			metrics.IsLeader.WithLabelValues(c.NodeName, leaseID.Name()).Set(0)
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
					cluster.arpHealthCheckLoop(ctx, c, cancelElection)
				})
			}

			metrics.LeaderTransitionsTotal.WithLabelValues(leaseID.Name()).Inc()
			metrics.IsLeader.WithLabelValues(c.NodeName, leaseID.Name()).Set(1)
			cluster.OnStartedLeading(ctx, c, em, bgpServer, killFunc)
		},
		OnStoppedLeading: func() {
			if !electionSession.IsCurrent() {
				return
			}
			metrics.IsLeader.WithLabelValues(c.NodeName, leaseID.Name()).Set(0)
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

func (cluster *Cluster) arpHealthCheckLoop(ctx context.Context, c *kubevip.Config, onFailure func()) {
	periodSeconds := c.ControlPlaneHealthCheck.PeriodSeconds
	if periodSeconds <= 0 {
		log.Warn("Invalid ARP health check period, using default", "configuredPeriod", periodSeconds,
			"default", kubevip.DefaultControlPlaneHealthCheckPeriodSeconds)
		periodSeconds = kubevip.DefaultControlPlaneHealthCheckPeriodSeconds
	}

	threshold := c.ControlPlaneHealthCheck.FailureThreshold
	if threshold <= 0 {
		log.Warn("Invalid ARP health check failure threshold, using default", "configuredThreshold", threshold,
			"default", kubevip.DefaultControlPlaneHealthCheckFailureThreshold)
		threshold = kubevip.DefaultControlPlaneHealthCheckFailureThreshold
	}
	period := time.Duration(periodSeconds) * time.Second

	probe, err := backend.New(&backend.Config{
		Type:    backend.HTTP,
		Address: c.ControlPlaneHealthCheck.Address,
		Client:  cluster.healthCheckHTTPClient,
	})
	if err != nil {
		log.Error("Failed to create ARP health check probe", "err", err)
		if ctx.Err() == nil {
			onFailure()
		}
		return
	}

	log.Info("Starting ARP health check",
		"address", c.ControlPlaneHealthCheck.Address,
		"period", period,
		"timeout", cluster.healthCheckHTTPClient.Timeout,
		"threshold", threshold,
	)

	consecutiveFailures := 0
	ticker := time.NewTicker(period)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		healthy, err := probe.Check(ctx)
		if ctx.Err() != nil {
			return
		}
		if healthy {
			consecutiveFailures = 0
		} else {
			consecutiveFailures++
			log.Warn("ARP control-plane health check failed", "consecutive", consecutiveFailures, "threshold", threshold, "err", err)

			if consecutiveFailures >= threshold {
				log.Warn("ARP control-plane health check threshold reached, relinquishing leadership")
				onFailure()
				return
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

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
