package loadbalancer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	log "log/slog"

	"github.com/cloudflare/ipvs"
	"github.com/cloudflare/ipvs/netmask"
	"github.com/kube-vip/kube-vip/pkg/backend"
	"github.com/kube-vip/kube-vip/pkg/sysctl"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/kube-vip/kube-vip/pkg/vip"
	"github.com/vishvananda/netlink"
)

/*
IPVS Architecture - for those that are interested

There are going to be a large number of end users that are using a VIP that exists within the same subnet
as the back end servers. This unfortunately will result in "packet" confusion with the destingation and
source becoming messed up by the IPVS NAT.

The solution is to perform two things !

First:
Set up kube-vip TCP port forwarder from the VIP:PORT to the IPVS:PORT

Second:
Start up a node watcher and a IPVS load balancer, the node balancer is responsible for adding/removing
the nodes from the IPVS load-balancer.

*/

const (
	ROUNDROBIN = "rr"
)

type IPVSLoadBalancer struct {
	client              ipvs.Client
	loadBalancerService ipvs.Service
	Port                uint16
	forwardingMethod    ipvs.ForwardType
	backendMap          backend.Map
	interval            int
	lock                sync.Mutex
	killFunc            func()
	killInProgress      bool
	address             string
	family              ipvs.AddressFamily
	kubeConfigPath      string
}

func NewIPVSLB(ctx context.Context, network vip.Network, port uint16, forwardingMethod string, backendHealthCheckInterval int,
	nftables bool, killFunc func(), wg *sync.WaitGroup, kubeConfigPath string) (*IPVSLoadBalancer, error) {
	log.Info("Starting IPVS LoadBalancer", "network", network)

	address := network.IP()

	// Create IPVS client
	c, err := ipvs.New()
	if err != nil {
		log.Error("ensure IPVS kernel modules are loaded")
		log.Error("error starting IPVS", "err", err)
		return nil, fmt.Errorf("starting IPVS: %w", err)
	}
	i, err := c.Info()
	if err != nil {
		log.Error("ensure IPVS kernel modules are loaded")
		log.Error("error retrieving IPVS info", "err", err)
		if errors.Is(err, os.ErrPermission) {
			log.Error("no permission to get IPVS info - please ensure that kube-vip is running with proper capabilities/privileged mode")
		}
		return nil, fmt.Errorf("retrieving IPVS: %w", err)
	}
	log.Info("IPVS Loadbalancer enabled", "version", fmt.Sprintf("%d.%d.%d", i.Version[0], i.Version[1], i.Version[2]))

	ip, family, err := ipAndFamily(address)
	if err != nil {
		return nil, fmt.Errorf("parsing IP address %q: %w", address, err)
	}

	if strings.ToLower(forwardingMethod) == "masquerade" {
		if err := enableProcSys("/proc/sys/net/ipv4/vs/conntrack", "net.ipv4.vs.conntrack"); err != nil {
			return nil, err
		}
		if family == ipvs.INET6 {
			if err := enableProcSys("/proc/sys/net/ipv6/conf/all/forwarding", "net.ipv6.conf.all.forwarding"); err != nil {
				return nil, err
			}
		} else {
			if err := enableProcSys("/proc/sys/net/ipv4/ip_forward", "net.ipv4.ip_forward"); err != nil {
				return nil, err
			}
		}
	}

	netMask := netmask.MaskFrom(31, vip.DefaultMaskIPv4) // For ipv4
	if family == ipvs.INET6 {
		netMask = netmask.MaskFrom(128, vip.DefaultMaskIPv6) // For ipv6
	}

	var fwmark uint32

	if nftables && forwardingMethod == "masquerade" && family == ipvs.INET {
		fwmark = network.IPVSMark()
	}

	// Generate out API Server LoadBalancer instance
	svc := ipvs.Service{
		Netmask:   netMask,
		Family:    family,
		Protocol:  ipvs.TCP,
		Port:      port,
		Address:   ip,
		Scheduler: ROUNDROBIN,
		FWMark:    fwmark,
	}

	var m ipvs.ForwardType
	switch strings.ToLower(forwardingMethod) {
	case "masquerade":
		m = ipvs.Masquerade
	case "local":
		m = ipvs.Local
	case "tunnel":
		m = ipvs.Tunnel
	case "directroute":
		m = ipvs.DirectRoute
	case "bypass":
		m = ipvs.Bypass
	default:
		m = ipvs.Local
		log.Warn("unknown forwarding method. Defaulting to Local")
	}

	if backendHealthCheckInterval <= 0 {
		backendHealthCheckInterval = 5
	}

	lb := &IPVSLoadBalancer{
		Port:                port,
		client:              c,
		loadBalancerService: svc,
		forwardingMethod:    m,
		interval:            backendHealthCheckInterval,
		backendMap:          make(backend.Map),
		killFunc:            killFunc,
		address:             address,
		family:              family,
		kubeConfigPath:      kubeConfigPath,
	}

	wg.Go(func() {
		lb.healthCheck(ctx)
	})

	// Return our created load-balancer
	return lb, nil
}

func enableProcSys(path, name string) error {
	isSet, err := sysctl.EnableProcSys(path)
	if err != nil {
		return fmt.Errorf("ensuring %s enabled: %w", name, err)
	}
	if isSet {
		log.Info(fmt.Sprintf("sysctl set %s to 1", name))
	}
	return nil
}

func (lb *IPVSLoadBalancer) RemoveIPVSLB() error {
	lb.lock.Lock()
	defer lb.lock.Unlock()

	log.Info("Stopping IPVS LoadBalancer", "address", lb.address)
	err := lb.client.RemoveService(lb.loadBalancerService)
	if err != nil {
		return fmt.Errorf("error removing existing IPVS service: %v", err)
	}
	return nil
}

func (lb *IPVSLoadBalancer) AddBackend(ctx context.Context, address string, port uint16) error {
	isLocal := false
	localityLookupFailed := false
	var err error

	// Discard backend if it is of different IP family than LB address.
	_, family, err := ipAndFamily(address)
	if err != nil {
		return fmt.Errorf("parsing IP address %q: %w", address, err)
	}
	if family != lb.family {
		return nil
	}

	if lb.forwardingMethod == ipvs.Local {
		log.Info("checking if backend is local", "addr", address)
		isLocal, err = lb.isLocal(address)
		if err != nil {
			localityLookupFailed = true
			log.Warn("checking if backend is local", "addr", address, "err", err)
		}
		log.Info("checked if backend is local", "addr", address, "local", isLocal)
	}

	backendEntry, err := backend.New(&backend.Config{
		Type:           backend.Discovery,
		Address:        address,
		Port:           port,
		KubeConfigPath: lb.kubeConfigPath,
	})
	if err != nil {
		return fmt.Errorf("failed to create IPVS backend for address %q, port %d: %w", address, port, err)
	}

	return lb.registerBackend(ctx, backendEntry, isLocal, localityLookupFailed)
}

// registerBackend probes b, adds it to IPVS when healthy and tracks it in the backend map.
func (lb *IPVSLoadBalancer) registerBackend(ctx context.Context, b backend.Backend, isLocal, localityLookupFailed bool) error {
	lb.lock.Lock()
	defer lb.lock.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry, ok := lb.backendMap[b.Key()]; ok {
		if !localityLookupFailed {
			entry.IsLocal = isLocal
		}
		return nil
	}

	checkErr := b.Check(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	isHealthy := checkErr == nil
	if checkErr != nil {
		log.Error("error checking backend", "address", b.Address(), "port", b.Port(), "err", checkErr)
	} else {
		err := lb.addBackend(b.Address(), b.Port())
		if err != nil {
			return err
		}
	}

	lb.backendMap.Add(&backend.Entry{Backend: b, Healthy: isHealthy, IsLocal: isLocal, Applied: isHealthy})
	return nil
}

func (lb *IPVSLoadBalancer) addBackend(address string, port uint16) error {
	// Check if this is the first backend
	backends, err := lb.client.Destinations(lb.loadBalancerService)
	if err != nil && strings.Contains(err.Error(), "file does not exist") {
		log.Error("querying backends", "err", err)
	}
	// If this is our first backend, then we can create the load-balancer service and add a backend
	if len(backends) == 0 {
		err = lb.client.CreateService(lb.loadBalancerService)
		// If we've an error it could be that the IPVS lb instance has been left from a previous leadership
		if err != nil && strings.Contains(err.Error(), "file exists") {
			log.Warn("load balancer for API server already exists, attempting to remove and re-create")
			err = lb.client.RemoveService(lb.loadBalancerService)
			if err != nil {
				return fmt.Errorf("error re-creating IPVS service: %v", err)
			}
			err = lb.client.CreateService(lb.loadBalancerService)
			if err != nil {
				return fmt.Errorf("error re-creating IPVS service: %v", err)
			}
		} else if err != nil {
			// Fatal error at this point as IPVS is probably not working
			log.Error("Unable to create an IPVS service, ensure IPVS kernel modules are loaded")
			log.Error("IPVS service", "err", err)
			return utils.WrapPanicError(err, "unable to create an IPVS service")

		}
		log.Info("load-Balancer services created", "address", lb.addrString(), "port", lb.Port)
	}

	ip, family, err := ipAndFamily(address)
	if err != nil {
		return fmt.Errorf("parsing IP address %q: %w", address, err)
	}

	// Ignore backends that use a different address family.
	// Looks like different families could be supported in tunnel mode...
	if family != lb.loadBalancerService.Family {
		return nil
	}

	dst := ipvs.Destination{
		Address:   ip,
		Port:      port,
		Family:    family,
		Weight:    1,
		FwdMethod: lb.forwardingMethod,
	}

	err = lb.client.CreateDestination(lb.loadBalancerService, dst)
	// Swallow error of existing back end, the node watcher may attempt to apply
	// the same back end multiple times
	if err != nil {
		if !strings.Contains(err.Error(), "file exists") {
			return fmt.Errorf("error creating backend: %v", err)
		}
		// file exists is fine, we will just return at this point
		return nil
	}
	log.Info("backend added", "src addr", lb.addrString(), "src port", lb.Port, "dst addr", address, "dst port", port)

	return nil
}

func (lb *IPVSLoadBalancer) RemoveBackend(address string, port uint16) error {
	lb.lock.Lock()
	defer lb.lock.Unlock()

	entry := lb.backendMap.Find(backend.Discovery, address, port)
	if entry != nil {
		err := lb.removeBackend(address, port)
		if err != nil {
			return err
		}
		delete(lb.backendMap, entry.Backend.Key())

		if entry.IsLocal && lb.forwardingMethod == ipvs.Local && !lb.localBackendExists() && lb.killFunc != nil {
			lb.requestRestart()
		}
	}

	return nil
}

func (lb *IPVSLoadBalancer) removeBackend(address string, port uint16) error {
	ip, family, err := ipAndFamily(address)
	if err != nil {
		return fmt.Errorf("parsing IP address %q: %w", address, err)
	}

	if family != lb.loadBalancerService.Family {
		return nil
	}

	dst := ipvs.Destination{
		Address: ip,
		Port:    port,
		Family:  family,
		Weight:  1,
	}
	err = lb.client.RemoveDestination(lb.loadBalancerService, dst)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("error removing backend: %v", err)
	}
	return nil
}

func (lb *IPVSLoadBalancer) addrString() string {
	return lb.loadBalancerService.Address.String()
}

func ipAndFamily(address string) (netip.Addr, ipvs.AddressFamily, error) {
	ipAddr := net.ParseIP(address)
	if ipAddr == nil {
		return netip.Addr{}, 0, fmt.Errorf("unable to parse IP address %s", address)
	}
	if ipAddr.To4() == nil {
		return netip.AddrFrom16([16]byte(ipAddr.To16())), ipvs.INET6, nil
	}
	return netip.AddrFrom4([4]byte(ipAddr.To4())), ipvs.INET, nil
}

func (lb *IPVSLoadBalancer) healthCheck(ctx context.Context) {
	interval := time.Duration(lb.interval) * time.Second
	err := backend.Watch(ctx, interval, func() error {
		lb.performHealthCheck(ctx)
		return nil
	}, false)
	if !errors.Is(err, ctx.Err()) {
		log.Error("IPVS health check loop stopped", "err", err)
	}
}

func (lb *IPVSLoadBalancer) requestRestart() {
	if !lb.killInProgress {
		log.Error("no healthy local backend available, restarting kube-vip")
		lb.killFunc()
		lb.killInProgress = true
	}
}

func (lb *IPVSLoadBalancer) performHealthCheck(ctx context.Context) {
	lb.lock.Lock()
	defer lb.lock.Unlock()

	if ctx.Err() != nil {
		return
	}

	anyUnhealthy := false

	for _, entry := range lb.backendMap {
		err := entry.Backend.Check(ctx)
		if err != nil {
			anyUnhealthy = true
			log.Error("error checking backend", "address", entry.Backend.Address(), "port", entry.Backend.Port(), "err", err)
		}

		if ctx.Err() != nil {
			return
		}

		entry.Healthy = err == nil

		if entry.Healthy == entry.Applied {
			continue
		}

		if entry.Healthy {
			log.Info("healthCheck succeeded - adding backend", "address", entry.Backend.Address(), "port", entry.Backend.Port())
			err = lb.addBackend(entry.Backend.Address(), entry.Backend.Port())
		} else {
			log.Info("healthCheck failed - removing backend", "address", entry.Backend.Address(), "port", entry.Backend.Port())
			err = lb.removeBackend(entry.Backend.Address(), entry.Backend.Port())
		}
		if err != nil {
			log.Error("updating IPVS backend", "address", entry.Backend.Address(), "port", entry.Backend.Port(), "err", err)
			continue
		}
		entry.Applied = entry.Healthy
	}

	if lb.forwardingMethod == ipvs.Local && anyUnhealthy && !lb.localBackendExists() && lb.killFunc != nil {
		lb.requestRestart()
	}
}

func (lb *IPVSLoadBalancer) isLocal(address string) (bool, error) {
	target := net.ParseIP(address)
	if target == nil {
		return false, fmt.Errorf("unable to parse IP address %s", address)
	}

	links, err := netlink.LinkList()
	if err != nil {
		return false, fmt.Errorf("listing links: %w", err)
	}

	return isLocalOnLinks(target, links, netlink.AddrList)
}

func isLocalOnLinks(target net.IP, links []netlink.Link, listAddresses func(netlink.Link, int) ([]netlink.Addr, error)) (bool, error) {
	family := netlink.FAMILY_V4
	if target.To4() == nil {
		family = netlink.FAMILY_V6
	}

	var lookupErr error
	for _, link := range links {
		if link.Type() == "veth" {
			continue
		}

		addrs, err := listAddresses(link, family)
		if err != nil {
			lookupErr = errors.Join(lookupErr, fmt.Errorf("link %s: %w", link.Attrs().Name, err))
			continue
		}

		for _, addr := range addrs {
			if addr.Scope != int(netlink.SCOPE_UNIVERSE) {
				continue
			}
			if addr.IP.Equal(target) {
				return true, nil
			}
		}
	}

	return false, lookupErr
}

func (lb *IPVSLoadBalancer) localBackendExists() bool {
	for _, entry := range lb.backendMap {
		if entry.IsLocal && entry.Healthy {
			return true
		}
	}
	return false
}
