package manager

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/kube-vip/kube-vip/pkg/nftables"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// dumpConfiguration prints the current configuration to stdout when SIGUSR1 is received
func (sm *Manager) dumpConfiguration(ctx context.Context) {
	sm.mutex.Lock()
	defer sm.mutex.Unlock()

	fmt.Printf("\n")
	fmt.Printf("================================================================================\n")
	fmt.Printf("                   KUBE-VIP CONFIGURATION DUMP\n")
	fmt.Printf("================================================================================\n")
	fmt.Printf("Timestamp: %s\n", time.Now().Format(time.RFC3339))
	fmt.Printf("Node Name: %s\n", sm.config.NodeName)
	fmt.Printf("Process ID: %d\n", os.Getpid())
	fmt.Printf("================================================================================\n")
	fmt.Printf("\n")

	sm.dumpConfigSection()
	sm.dumpBGPSection(ctx)
	sm.dumpARPSection()
	sm.dumpServicesSection(ctx)
	sm.dumpNetworkInterfacesSection()
	sm.dumpLeaderElectionSection()
	sm.dumpRuntimeSection()
	sm.dumpNFTablesSection()
	fmt.Printf("================================================================================\n")
	fmt.Printf("                   END OF CONFIGURATION DUMP\n")
	fmt.Printf("================================================================================\n")
	fmt.Printf("\n")
}

func (sm *Manager) dumpConfigSection() {
	fmt.Printf("--- BASIC CONFIGURATION ---\n")
	fmt.Printf("VIP: %s\n", sm.config.Address)
	fmt.Printf("VIP Subnet: %s\n", sm.config.VIPSubnet)
	fmt.Printf("Port: %d\n", sm.config.Port)
	fmt.Printf("Namespace: %s\n", sm.config.Namespace)
	fmt.Printf("Instance Name: %s\n", sm.config.InstanceName)
	fmt.Printf("Service Namespace: %s\n", sm.config.ServiceNamespace)
	fmt.Printf("Interface: %s\n", sm.config.Interface)
	fmt.Printf("Services Interface: %s\n", sm.config.ServicesInterface)
	fmt.Printf("Single Node Mode: %t\n", sm.config.SingleNode)
	fmt.Printf("Start As Leader: %t\n", sm.config.StartAsLeader)
	fmt.Printf("\n")
}

func (sm *Manager) dumpBGPSection(ctx context.Context) {
	fmt.Printf("--- BGP CONFIGURATION ---\n")
	fmt.Printf("BGP Enabled: %t\n", sm.config.EnableBGP)
	if sm.config.EnableBGP {
		fmt.Printf("BGP AS: %d\n", sm.config.BGPConfig.AS)
		fmt.Printf("BGP Router ID: %s\n", sm.config.BGPConfig.RouterID)
		fmt.Printf("BGP Source IP: %s\n", sm.config.BGPConfig.SourceIP)
		fmt.Printf("BGP Source Interface: %s\n", sm.config.BGPConfig.SourceIF)
		fmt.Printf("BGP Hold Time: %d\n", sm.config.BGPConfig.HoldTime)
		fmt.Printf("BGP Keepalive Interval: %d\n", sm.config.BGPConfig.KeepaliveInterval)
		fmt.Printf("BGP Communities: %s\n", strings.Join(sm.config.BGPConfig.Communities, ","))
		fmt.Printf("BGP Large Communities: %s\n", strings.Join(sm.config.BGPConfig.LargeCommunities, ","))
		fmt.Printf("BGP Peers: %d\n", len(sm.config.BGPConfig.Peers))
		for i, peer := range sm.config.BGPConfig.Peers {
			fmt.Printf("  Peer %d: %s:%d (AS: %d, MultiHop: %t)\n",
				i+1, peer.Address, peer.Port, peer.AS, peer.MultiHop)
		}
		fmt.Printf("BMP Servers: %d\n", len(sm.config.BGPConfig.BMP.Servers))
		for i, server := range sm.config.BGPConfig.BMP.Servers {
			fmt.Printf("  BMP Server %d: %s\n", i+1, server)
		}
		if len(sm.config.BGPConfig.BMP.Servers) != 0 {
			fmt.Printf("BMP Policy: %s\n", sm.config.BGPConfig.BMP.Policy)
			fmt.Printf("BMP Statistics Timeout: %d\n", sm.config.BGPConfig.BMP.StatisticsTimeout)
		}
		fmt.Printf("\n--- ACTIVE BGP RIB STATE ---\n")
		sm.dumpBGPRoutes(ctx)
	}
	fmt.Printf("\n")
}

func (sm *Manager) dumpARPSection() {
	fmt.Printf("--- ARP/NDP CONFIGURATION ---\n")
	fmt.Printf("ARP Enabled: %t\n", sm.config.EnableARP)
	if sm.config.EnableARP {
		fmt.Printf("ARP Broadcast Rate: %d\n", sm.config.ArpBroadcastRate)
	}
	fmt.Printf("Wireguard Enabled: %t\n", sm.config.EnableWireguard)
	fmt.Printf("Routing Table Enabled: %t\n", sm.config.EnableRoutingTable)
	if sm.config.EnableRoutingTable {
		fmt.Printf("Routing Table ID: %d\n", sm.config.RoutingTableID)
		fmt.Printf("Routing Protocol: %d\n", sm.config.RoutingProtocol)
		fmt.Printf("Clean Routing Table: %t\n", sm.config.CleanRoutingTable)
	}
	fmt.Printf("\n")
}

func (sm *Manager) dumpServicesSection(ctx context.Context) {
	fmt.Printf("--- SERVICES CONFIGURATION ---\n")
	fmt.Printf("Services Enabled: %t\n", sm.config.EnableServices)
	if sm.config.EnableServices {
		fmt.Printf("Services Election: %t\n", sm.config.EnableServicesElection)
		fmt.Printf("Load Balancer Class Only: %t\n", sm.config.LoadBalancerClassOnly)
		fmt.Printf("Load Balancer Class Name: %s\n", sm.config.LoadBalancerClassName)
		fmt.Printf("Disable Service Updates: %t\n", sm.config.DisableServiceUpdates)
		fmt.Printf("Enable Endpoints: %t\n", sm.config.EnableEndpoints)
		fmt.Printf("Service Security Enabled: %t\n", sm.config.EnableServiceSecurity)

		if sm.svcProcessor != nil {
			services := sm.svcProcessor.ServiceSnapshots()
			fmt.Printf("Kube-vip Active Service Instances: %d\n", len(services))
			for i, svc := range services {
				vipConfigs := ""
				for j, cfg := range svc.Status.LoadBalancer.Ingress {
					if j > 0 {
						vipConfigs += ", "
					}
					vipConfigs += cfg.IP
				}
				fmt.Printf("  Service %d: %s/%s (Type: %s, VIPs: %s)\n",
					i+1, svc.Namespace, svc.Name, svc.Spec.Type, vipConfigs)
			}
		}
		if sm.clientSet != nil {
			fmt.Println()
			// Kubernetes configuration
			fmt.Println("--- KUBERNETES CONFIGURATION (SERVICES/ENDPOINTSLICES) ---")

			fmt.Println("Service Configuration:")
			svcList, err := sm.clientSet.CoreV1().Services(v1.NamespaceAll).List(ctx, metav1.ListOptions{})
			if err != nil {
				fmt.Println("Unable to retrieve all Services")
			} else {
				for x := range svcList.Items {

					// Build all addresses
					vipConfigs := ""
					for j, cfg := range svcList.Items[x].Status.LoadBalancer.Ingress {
						if j > 0 {
							vipConfigs += ", "
						}
						vipConfigs += cfg.IP
					}
					fmt.Printf("Name=%s, UUID=%s, Addresses=%s\n", svcList.Items[x].Name, string(svcList.Items[x].UID), vipConfigs)
				}
				fmt.Println()
			}

			fmt.Println("EndpointSlice Configuration (note endpoint names have -XXXXX prefixed):")
			epList, err := sm.clientSet.DiscoveryV1().EndpointSlices(v1.NamespaceAll).List(ctx, metav1.ListOptions{})
			if err != nil {
				fmt.Println("Unable to retrieve all EndpointSlices")
			} else {
				for x := range epList.Items {
					// Build all addresses
					fmt.Printf("  Endpoint Slice Name: %s\n", epList.Items[x].Name)
					for _, ep := range epList.Items[x].Endpoints {
						endpoints := ""
						for i, addresses := range ep.Addresses {
							if i > 0 {
								endpoints += ", "
							}
							endpoints += addresses
						}
						nodeName := "Unknown"
						targetPod := "Unknown"
						if ep.NodeName != nil {
							nodeName = *ep.NodeName
						}
						if ep.TargetRef != nil {
							targetPod = ep.TargetRef.Name
						}
						fmt.Printf("\tNode: %s, Target Pod:%s, Addresses: %s\n", nodeName, targetPod, endpoints)
					}
				}
			}
		}
	}
	fmt.Printf("\n")
}

func (sm *Manager) dumpNetworkInterfacesSection() {
	fmt.Printf("--- NETWORK INTERFACES ---\n")
	fmt.Printf("Network Interface Manager: %t\n", sm.intfMgr != nil)
	fmt.Printf("ARP Manager: %t\n", sm.arpMgr != nil)
	fmt.Printf("\n")
}

func (sm *Manager) dumpLeaderElectionSection() {
	fmt.Printf("--- LEADER ELECTION CONFIGURATION ---\n")
	fmt.Printf("Control Plane Enabled: %t\n", sm.config.EnableControlPlane)
	if sm.config.EnableControlPlane {
		fmt.Printf("Detect Control Plane: %t\n", sm.config.DetectControlPlane)
	}
	fmt.Printf("Leader Election Type: %s\n", sm.config.LeaderElectionType)
	fmt.Printf("Leader Election Enabled: %t\n", sm.config.EnableLeaderElection)
	if sm.config.EnableLeaderElection {
		fmt.Printf("Lease Name: %s\n", sm.config.LeaseName)
		fmt.Printf("Lease Duration: %d seconds\n", sm.config.LeaseDuration)
		fmt.Printf("Renew Deadline: %d seconds\n", sm.config.RenewDeadline)
		fmt.Printf("Retry Period: %d seconds\n", sm.config.RetryPeriod)
	}
	fmt.Printf("Services Lease Name: %s\n", sm.config.ServicesLeaseName)
	fmt.Printf("Node Labeling Enabled: %t\n", sm.config.EnableNodeLabeling)
	fmt.Printf("\n")
}

func (sm *Manager) dumpRuntimeSection() {
	fmt.Printf("--- RUNTIME STATISTICS ---\n")
	fmt.Printf("Load Balancer Enabled: %t\n", sm.config.EnableLoadBalancer)
	if sm.config.EnableLoadBalancer {
		fmt.Printf("Load Balancer Port: %d\n", sm.config.LoadBalancerPort)
		fmt.Printf("Load Balancer Forwarding Method: %s\n", sm.config.LoadBalancerForwardingMethod)
		fmt.Printf("Load Balancers Configured: %d\n", len(sm.config.LoadBalancers))
	}
	fmt.Printf("Prometheus HTTP Server: %s\n", sm.config.PrometheusHTTPServer)
	fmt.Printf("pprof Enabled: %t\n", sm.config.EnablePprof)
	if sm.config.EnablePprof {
		fmt.Printf("pprof HTTP Server: %s\n", sm.config.PprofHTTPServer)
	}
	fmt.Printf("Health Check Port: %d\n", sm.config.HealthCheckPort)
	fmt.Printf("UPNP Enabled: %t\n", sm.config.EnableUPNP)
	fmt.Printf("Egress Clean Enabled: %t\n", sm.config.EgressClean)
	if sm.config.EgressClean {
		fmt.Printf("Egress with nftables: %t\n", sm.config.EgressWithNftables)
		fmt.Printf("Egress nftables table name: %s\n", nftables.EgressTableBaseNameForInstance(sm.config.InstanceName))
		fmt.Printf("Egress Pod CIDR: %s\n", sm.config.EgressPodCidr)
		fmt.Printf("Egress Service CIDR: %s\n", sm.config.EgressServiceCidr)
	}
	fmt.Printf("\n")
}

func (sm *Manager) dumpNFTablesSection() {
	fmt.Printf("--- NFTABLES CONFIGURATION ---\n")
	chains, err := nftables.ListChains()
	if err != nil {
		fmt.Printf("Unable to retrieve NFTables chains, error=%s", err)
	}
	for x := range chains {
		fmt.Printf("Chain: %s\n", chains[x])
	}
	fmt.Println()
}

func (sm *Manager) dumpBGPRoutes(ctx context.Context) {
	if sm.bgpServer == nil {
		fmt.Printf("  BGP Server instance is inactive or uninitialized\n")
		return
	}

	// Create a short-lived execution window so a stuck BGP loop won't hang the entire SIGUSR1 routine
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	for _, isIPv6 := range []bool{false, true} {
		label := "IPv4"
		if isIPv6 {
			label = "IPv6"
		}

		routes, err := sm.bgpServer.ListAdvertisedRoutes(queryCtx, isIPv6)
		if err != nil {
			fmt.Printf("  Error fetching %s routes: %v\n", label, err)
			continue
		}

		if len(routes) == 0 {
			fmt.Printf("  No %s routes found in global RIB\n", label)
			continue
		}

		fmt.Printf("  %-18s | %-15s | %s\n", "Prefix", "Next Hop", "Discovered/Updated")
		fmt.Printf("  ------------------------------------------------------------\n")

		for _, dest := range routes {
			for _, path := range dest.Paths {
				nextHop := "N/A"
				if path.NeighborIp != "" {
					nextHop = path.NeighborIp
				}

				var timeStr string
				if path.Age != nil {
					timeStr = path.Age.AsTime().Format("15:04:05")
				} else {
					timeStr = "Unknown"
				}

				fmt.Printf("  %-18s | %-15s | %s\n", dest.Prefix, nextHop, timeStr)
			}
		}
		fmt.Println()
	}
}
