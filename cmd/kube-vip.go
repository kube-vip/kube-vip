package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	log "log/slog"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kube-vip/kube-vip/pkg/debouncer"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/manager"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/kube-vip/kube-vip/pkg/vip"
)

// Is an option to set the image
var image string

// Is kube-vip running within cluster
var inCluster bool

// ConfigMap name within a Kubernetes cluster
var configMap string

// Points to a kubernetes configuration file
var kubeConfigPath string

// Release - this struct contains the release information populated when building kube-vip
var Release struct {
	Version string
	Build   string
}

// Structs used via the various subcommands
var (
	initConfig       kubevip.Config
	initLoadBalancer kubevip.LoadBalancer
)

var kubeVipCmd = &cobra.Command{
	Use:           "kube-vip",
	Short:         "This is a server for providing a Virtual IP and load-balancer for the Kubernetes control-plane",
	SilenceErrors: true,
}

func init() {
	// Defaults without a corresponding flag must exist before lower-priority
	// configuration sources are overlaid.
	initConfig.ArpBroadcastRate = 3000

	// Basic flags
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.Interface, "interface", "", "Name of the interface to bind to")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ServicesInterface, "serviceInterface", "", "Name of the interface to bind to (for services)")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.AllowInterfaceNotUp, "allowInterfaceNotUp", false, "Allow kube-vip to start even if the interface is not up")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.VIP, "vip", "", "The Virtual IP address")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.VIPSubnet, "vipSubnet", "", "The Virtual IP address subnet e.g. /32 /24 /8 etc.. (Default to 32 for IPv4 and 128 for IPv6)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.NodeName, "nodeName", "", "Name to be used for lease holder. Must be unique for each node/instance")

	// VIP flags
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.Address, "address", "", "an address (IP or DNS name) to use as a VIP")
	kubeVipCmd.PersistentFlags().Uint16Var(&initConfig.Port, "port", 6443, "Port for the VIP")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableARP, "arp", false, "Enable Arp for VIP changes")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableWireguard, "wireguard", false, "Enable Wireguard for services VIPs")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableRoutingTable, "table", false, "Enable Routing Table for services VIPs")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.PreserveVIPOnLeadershipLoss, "preserveVipOnLeadershipLoss", false, "Preserve ARP VIP addresses on interface when leadership is lost (default: false for backward compatibility)")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.LoseLeadership, "loseLeadership", false, "Lose leadership when VIP interface goes down")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.LoseLeadershipTimeoutSeconds, "loseLeadershipTimeoutSeconds", 30, "Timeout before re-electing a leader when the VIP interface is down")
	// Keep accepting the original, misspelled flag name so existing command lines continue to work
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.LoseLeadershipTimeoutSeconds, "loseLeadershiptTimeoutSeconds", 30, "Timeout before re-electing a leader when the VIP interface is down")
	_ = kubeVipCmd.PersistentFlags().MarkDeprecated("loseLeadershiptTimeoutSeconds", "use --loseLeadershipTimeoutSeconds instead")

	// LoadBalancer flags
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableLoadBalancer, "enableLoadBalancer", false, "enable loadbalancing on the VIP with IPVS")
	kubeVipCmd.PersistentFlags().Uint16Var(&initConfig.LoadBalancerPort, "lbPort", 6443, "loadbalancer port for the VIP")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.LoadBalancerForwardingMethod, "lbForwardingMethod", "local", "loadbalancer forwarding method")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.DDNS, "ddns", false, "use Dynamic DNS + DHCP to allocate VIP for address")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.MirrorDestInterface, "mirrorDestInterface", "", "network interface where all traffic that traverses the service interface will be mirrored to. Source interface will use default interface is servicesInterface is not set.")

	// Clustering type (leaderElection)
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableLeaderElection, "leaderElection", false, "Use the Kubernetes leader election mechanism for clustering")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.LeaderElectionType, "leaderElectionType", "kubernetes", "Defines the backend to run the leader election: kubernetes or etcd. Defaults to kubernetes.")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.LeaseName, "leaseName", "plndr-cp-lock", "Name of the lease that is used for leader election")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.LeaseDuration, "leaseDuration", 15, "Length of time (in seconds) a Kubernetes leader lease can be held for")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.RenewDeadline, "leaseRenewDuration", 10, "Length of time (in seconds) a Kubernetes leader can attempt to renew its lease")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.RetryPeriod, "leaseRetry", 2, "Length of time (in seconds) the LeaderElector clients should wait between tries of actions")

	// BGP flags
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableBGP, "bgp", false, "This will enable BGP support within kube-vip")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.BGPAttachIPToInterface, "bgpAttachIPToInterface", false, "Assign BGP service VIPs to the configured interface")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPConfig.RouterID, "bgpRouterID", "", "The routerID for the bgp server")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPConfig.SourceIF, "sourceIF", "", "The source interface for bgp peering (not to be used with sourceIP)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPConfig.SourceIP, "sourceIP", "", "The source address for bgp peering (not to be used with sourceIF)")
	kubeVipCmd.PersistentFlags().Uint32Var(&initConfig.BGPConfig.AS, "localAS", 65000, "The local AS number for the bgp server")
	kubeVipCmd.PersistentFlags().Uint64Var(&initConfig.BGPConfig.HoldTime, "bgpHoldTimer", 30, "The hold timer for all bgp peers (it defines the time a session is held)")
	kubeVipCmd.PersistentFlags().Uint64Var(&initConfig.BGPConfig.KeepaliveInterval, "bgpKeepAliveInterval", 10, "The keepalive interval for all bgp peers (it defines the heartbeat of keepalive messages)")
	kubeVipCmd.PersistentFlags().StringSliceVar(&initConfig.BGPConfig.Communities, "bgpCommunities", []string{}, "Comma separated BGP communities attached to all advertised routes, format: <0-65535>:<0-65535> or a well-known community name such as no-export")
	kubeVipCmd.PersistentFlags().StringSliceVar(&initConfig.BGPConfig.LargeCommunities, "bgpLargeCommunities", []string{}, "Comma separated BGP large communities attached to all advertised routes, format: <0-4294967295>:<0-4294967295>:<0-4294967295>")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPPeerConfig.Address, "peerAddress", "", "The address of a BGP peer")
	kubeVipCmd.PersistentFlags().Uint32Var(&initConfig.BGPPeerConfig.AS, "peerAS", 65000, "The AS number for a BGP peer")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPPeerConfig.Password, "peerPass", "", "The md5 password for a BGP peer")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.BGPPeerConfig.MultiHop, "multihop", false, "This will enable BGP multihop support")
	kubeVipCmd.PersistentFlags().StringSliceVar(&initConfig.BGPPeers, "bgppeers", []string{}, "Comma separated BGP Peer, format: address:as:password:multihop")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.Annotations, "annotations", "", "Set Node annotations prefix for parsing")

	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.BGPConfig.Zebra.Enabled, "zebra", false, "This will enable Zebra support within kube-vip")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPConfig.Zebra.URL, "zebraUrl", "unix:/var/run/frr/zserv.api", "Path to the unix domain socket for connecting to Zebra daemon")
	kubeVipCmd.PersistentFlags().Uint32Var(&initConfig.BGPConfig.Zebra.Version, "zebraVersion", 6, "Zebra API Version")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPConfig.Zebra.SoftwareName, "zebraSoftwareName", "frr8.3", "Software Name for Zebra")
	kubeVipCmd.PersistentFlags().StringSliceVar(&initConfig.BGPConfig.BMP.Servers, "bgpBmpServers", []string{}, "Comma separated BGP Monitoring Protocol (BMP) stations to report BGP peers and routes to, format: <IPv4 address>[:<port>] or [<IPv6 address>][:<port>] (default port 11019)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.BGPConfig.BMP.Policy, "bgpBmpPolicy", kubevip.BMPPolicyLocalRIB, "BMP route monitoring policy: pre-policy, post-policy, local-rib (the routes kube-vip advertises) or all")
	kubeVipCmd.PersistentFlags().Uint16Var(&initConfig.BGPConfig.BMP.StatisticsTimeout, "bgpBmpStatisticsTimeout", 0, "Interval in seconds between BMP Statistics Reports, between 15 and 65535 (0 disables them)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ControlPlaneHealthCheck.Address, "controlPlaneHealthCheckAddress", "", "URL to poll for the control-plane health check")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.ControlPlaneHealthCheck.PeriodSeconds, "controlPlaneHealthCheckPeriodSeconds", kubevip.DefaultControlPlaneHealthCheckPeriodSeconds, "Seconds between control-plane health checks")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.ControlPlaneHealthCheck.TimeoutSeconds, "controlPlaneHealthCheckTimeoutSeconds", 3, "Timeout for each control-plane health check request")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.ControlPlaneHealthCheck.FailureThreshold, "controlPlaneHealthCheckFailureThreshold", kubevip.DefaultControlPlaneHealthCheckFailureThreshold, "Consecutive control-plane health check failures before withdrawing the BGP route or relinquishing ARP leadership")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ControlPlaneHealthCheck.CAPath, "controlPlaneHealthCheckCAPath", "", "Path to CA certificate for TLS verification when the control-plane health check URL is HTTPS")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ControlPlaneHealthCheck.ClientCertPath, "controlPlaneHealthCheckClientCertPath", "", "Path to client certificate for HTTPS control-plane health check authentication")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ControlPlaneHealthCheck.ClientKeyPath, "controlPlaneHealthCheckClientKeyPath", "", "Path to client private key for HTTPS control-plane health check authentication")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.ControlPlaneHealthCheck.GateVIP, "controlPlaneHealthCheckGateVIP", false, "Add the VIP to the interface only while the control-plane health check passes (BGP without leader election). The health check address must not point at the VIP")

	// Namespace for kube-vip
	kubeVipCmd.PersistentFlags().StringVarP(&initConfig.Namespace, "namespace", "n", "kube-system", "The namespace for the configmap defined within the cluster")

	// Manage logging
	kubeVipCmd.PersistentFlags().Int32Var(&initConfig.Logging, "log", 0, "Set the level of logging")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.LogFormat, "logFormat", "text", "Log output format (text or json)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.LogTimestampFormat, "logTimestampFormat", "rfc3339", "JSON log timestamp format (rfc3339 or unix-ms; ignored for text logs)")

	// Service flags
	kubeVipService.Flags().StringVarP(&configMap, "configMap", "c", "plndr", "The configuration map defined within the cluster")

	// Routing Table flags
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.RoutingTableID, "tableID", 198, "The routing table used for all table entries")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.RoutingTableType, "tableType", unix.RTN_UNICAST, "The type of route that will be added to the routing table")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.RoutingProtocol, "routingProtocol", 248, "The routing protocol value used to create routes")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.CleanRoutingTable, "cleanRoutingTable", false, "Clean routing table of redundant routes on start")

	// Behaviour flags
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableControlPlane, "controlplane", false, "Enable HA for control plane")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.DetectControlPlane, "autodetectcp", false, "Determine working address for control plane (from loopback)")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableServices, "services", false, "Enable Kubernetes services")

	// Extended behaviour flags
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableServicesElection, "servicesElection", false, "Enable leader election per kubernetes service")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.LoadBalancerClassOnly, "lbClassOnly", false, fmt.Sprintf("Enable load balancing only for services with LoadBalancerClass %q", kubevip.LBClassName))
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.LoadBalancerClassName, "lbClassName", kubevip.LBClassName, fmt.Sprintf("Name of load balancer class for kube-VIP, defaults to %q", kubevip.LBClassName))
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.LoadBalancerClassLegacyHandling, "lbClassNameLegacyHandling", true, "Use legacy LoadBalancer class name handling (e.g. accepting services both with empty and non-empty class)")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableServiceSecurity, "onlyAllowTrafficServicePorts", false, "Only allow traffic to service ports, others will be dropped, defaults to false")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableNodeLabeling, "enableNodeLabeling", false, fmt.Sprintf("Enable leader node labeling with %q, defaults to false", kubevip.HasIP))
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ServicesLeaseName, "servicesLeaseName", "plndr-svcs-lock", "Name of the lease that is used for leader election for services (in arp mode)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.DNSMode, "dnsMode", "first", "Name of the mode that DNS lookup will be performed (first, ipv4, ipv6, dual)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.DHCPMode, "dhcpMode", strings.ToLower(utils.IPv4Family), "Mode DHCP resolving will use to obtain IP addresses (ipv4, ipv6, dual)")
	kubeVipCmd.PersistentFlags().UintVar(&initConfig.DHCPBackoffAttempts, "dhcpBackoffAttempts", kubevip.DefaultDHCPBackoffAttempts,
		fmt.Sprintf("number of times DHCP client will try to obtain an IP address (defaults to: %d, 0 for unlimited retries)", kubevip.DefaultDHCPBackoffAttempts))
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.DisableServiceUpdates, "disableServiceUpdates", false, "If true, kube-vip will process services as usual, but will not update service's Status.LoadBalancer.Ingress slice")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnableEndpoints, "enableEndpoints", false, "If enabled, kube-vip will only advertise services, but will use the (deprecated since v1.33) endpoints for IP addresses")
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.LoInterfaceGlobalScope, "loInterfaceGlobalScope", false, "If true, kube-vip will set global scope when using the lo interface, otherwise a host scope will be used by default")
	kubeVipCmd.PersistentFlags().IntVar(&initConfig.HealthCheckPort, "healthCheckPort", 0, "If set to non-zero (> 1024), then this is the port that the healthcheck will listen on")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.DebounceTime, "debounceTime", debouncer.DefaultTime,
		"Configures the time that the event debouncer will wait for the events arrival (default 0s - debouncer disabled, enable with min. 200ms)")

	// Prometheus HTTP Server
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.PrometheusHTTPServer, "prometheusHTTPServer", ":2112", "Host and port used to expose Prometheus metrics via an HTTP server")

	// pprof HTTP Server
	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EnablePprof, "enablePprof", false, "Expose the pprof profiling endpoints (debug only, they are unauthenticated)")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.PprofHTTPServer, "pprofHTTPServer", metrics.DefaultPprofHTTPServer,
		"Host and port used to expose the pprof endpoints, only used with --enablePprof")

	// Etcd
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.Etcd.CAFile, "etcdCACert", "", "Verify certificates of TLS-enabled secure servers using this CA bundle file")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.Etcd.ClientCertFile, "etcdCert", "", "Identify secure client using this TLS certificate file")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.Etcd.ClientKeyFile, "etcdKey", "", "Identify secure client using this TLS key file")
	kubeVipCmd.PersistentFlags().StringSliceVar(&initConfig.Etcd.Endpoints, "etcdEndpoints", nil, "Etcd member endpoints")

	// Kubernetes client specific flags
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.K8sConfigFile, "k8sConfigPath", "/etc/kubernetes/admin.conf", "Path to the configuration file used with the Kubernetes client")

	// Configuration file flag
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.ConfigFile, "config-file", "", "Path to a JSON/YAML configuration file to load settings from")
	kubeVipCmd.PersistentFlags().StringVar(&initConfig.InstanceName, "instanceName", "", "Unique name for this kube-vip instance (currently used to isolate nftables egress tables)")

	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.EgressWithNftables, "egressWithNftables", true, "Use nftables-based egress implementation")
	kubeVipCmd.PersistentFlags().Uint32Var(&initConfig.EgressVerificationInterval, "egressVerificationInterval",
		kubevip.DefaultEgressVerificationInterval, "Interval in seconds between native egress SNAT rule checks (0 uses the default)")

	kubeVipCmd.PersistentFlags().BoolVar(&initConfig.PerServiceElectionOnDemand, "perServiceElectionOnDemand", false, "Allow kube-vip to use per-service election for annotated services")

	kubeVipCmd.AddCommand(kubeKubeadm)
	kubeVipCmd.AddCommand(kubeManifest)
	kubeVipCmd.AddCommand(kubeVipManager)
	kubeVipCmd.AddCommand(kubeVipSample)
	kubeVipCmd.AddCommand(kubeVipService)
	kubeVipCmd.AddCommand(kubeVipVersion)

	// Set the logging level for all subsequent functions
	log.SetLogLoggerLevel(log.Level(initConfig.Logging))
}

// Execute - starts the command parsing process
func Execute() int {
	cmd, err := kubeVipCmd.ExecuteC()
	if err != nil {
		log.Error("command failed", "err", err)
		if cmd == kubeVipCmd {
			_ = cmd.Usage()
		}
		return 1
	}
	return 0
}

var kubeVipVersion = &cobra.Command{
	Use:   "version",
	Short: "Version and Release information about the Kubernetes Virtual IP Server",
	Run: func(cmd *cobra.Command, args []string) { //nolint TODO
		fmt.Printf("Kube-VIP Release Information\n")
		fmt.Printf("Version:  %s\n", Release.Version)
		fmt.Printf("Build:    %s\n", Release.Build)
	},
}

var kubeVipSample = &cobra.Command{
	Use:   "sample",
	Short: "Generate a Sample configuration",
	Run: func(cmd *cobra.Command, args []string) { //nolint TODO
		_ = cmd.Help()
	},
}

var kubeVipService = &cobra.Command{
	Use:   "service",
	Short: "Start the Virtual IP / Load balancer as a service within a Kubernetes cluster",
	RunE: func(cmd *cobra.Command, args []string) error { //nolint TODO
		cmd.SilenceUsage = true

		if err := loadRuntimeConfig(cmd); err != nil {
			return err
		}
		configureLogging(&initConfig)
		var err error
		if err := initConfig.Validate(); err != nil {
			return fmt.Errorf("validating configuration: %w", err)
		}

		// Change RTN_UNSPEC to default type
		if initConfig.RoutingProtocol == unix.RTN_UNSPEC {
			initConfig.RoutingProtocol = unix.RTN_UNICAST
		}

		if err := initConfig.CheckInterface(); err != nil {
			return fmt.Errorf("checking interface: %w", err)
		}

		// User Environment variables as an option to make manifest clearer
		envConfigMap := os.Getenv("vip_configmap")
		if envConfigMap != "" {
			configMap = envConfigMap
		}

		// Legacy vip_address requires vip_subnet for control-plane ARP, BGP, and Routing Table modes.
		if initConfig.EnableControlPlane &&
			(initConfig.EnableARP || initConfig.EnableBGP || initConfig.EnableRoutingTable) {
			if err := initConfig.CheckSubnetExists(); err != nil {
				return fmt.Errorf("checking subnet exists if vip_address defined: %w", err)
			}
		}

		// Ensure there is an address to generate the CIDR from
		if initConfig.VIPSubnet == "" && initConfig.Address != "" {
			initConfig.VIPSubnet, err = GenerateCidrRange(initConfig.Address, initConfig.DNSMode)
			if err != nil {
				return fmt.Errorf("generating CIDR: %w", err)
			}
		}

		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()

		// Define the new service manager
		mgr, err := manager.New(ctx, configMap, &initConfig)
		if err != nil {
			return fmt.Errorf("new manager: %w", err)
		}

		// Start the service manager, this will watch the config Map and construct kube-vip services for it
		err = mgr.Start(ctx)
		if err != nil {
			return fmt.Errorf("manager start: %w", err)
		}
		return nil
	},
}

var kubeVipManager = &cobra.Command{
	Use:   "manager",
	Short: "Start the kube-vip manager",
	RunE: func(cmd *cobra.Command, args []string) error { //nolint TODO
		cmd.SilenceUsage = true

		if err := loadRuntimeConfig(cmd); err != nil {
			return err
		}
		configureLogging(&initConfig)
		var err error
		if err := initConfig.Validate(); err != nil {
			return fmt.Errorf("validating configuration: %w", err)
		}

		// Change RTN_UNSPEC to default type
		if initConfig.RoutingProtocol == unix.RTN_UNSPEC {
			initConfig.RoutingProtocol = unix.RTN_UNICAST
		}

		// Legacy vip_address requires vip_subnet for control-plane ARP, BGP, and Routing Table modes.
		if initConfig.EnableControlPlane &&
			(initConfig.EnableARP || initConfig.EnableBGP || initConfig.EnableRoutingTable) {
			if err := initConfig.CheckSubnetExists(); err != nil {
				return fmt.Errorf("checking subnet exists if vip_address defined: %w", err)
			}
		}

		// Ensure there is an address to generate the CIDR from
		if initConfig.VIPSubnet == "" && initConfig.Address != "" {
			initConfig.VIPSubnet, err = GenerateCidrRange(initConfig.Address, initConfig.DNSMode)
			if err != nil {
				return fmt.Errorf("generating CIDR: %w", err)
			}
		}

		// Welome messages
		log.Info("kube-vip.io", "version", Release.Version, "build", Release.Build)

		wg := sync.WaitGroup{}
		defer wg.Wait()

		// create main manager context
		ctx, cancel := context.WithCancelCause(cmd.Context())
		defer cancel(nil)

		metrics.RegisterPrometheusMetrics()

		// start prometheus server
		if initConfig.PrometheusHTTPServer != "" {
			wg.Go(func() {
				if err := metrics.Serve(ctx, metrics.ServerConfig{
					Addr: initConfig.PrometheusHTTPServer,
				}); err != nil {
					// Continue even if metrics server fails
					log.Error("prometheus HTTP server", "err", err)
				}
			})
		}

		// start pprof server
		if initConfig.EnablePprof {
			wg.Go(func() {
				if err := metrics.ServePprof(ctx, metrics.ServerConfig{
					Addr: initConfig.PprofHTTPServer,
				}); err != nil {
					// Continue even if pprof server fails
					log.Error("pprof HTTP server", "err", err)
				}
			})
		}

		// Determine the kube-vip mode
		var (
			mode         string
			modesEnabled int
		)
		if initConfig.EnableARP {
			mode = "ARP"
			modesEnabled++
		}

		if initConfig.EnableBGP {
			mode = "BGP"
			modesEnabled++
		}

		if initConfig.EnableWireguard {
			mode = "Wireguard"
			modesEnabled++
		}

		if initConfig.EnableRoutingTable {
			mode = "Routing Table"
			modesEnabled++
		}

		if mode == "" {
			return fmt.Errorf("no valid kube-vip mode detected, ensure a supported mode is configured")
		}

		if modesEnabled > 1 {
			return fmt.Errorf("multiple kube-vip modes detected, ensure only one mode is configured")
		}

		// Provide configuration to output/logging
		log.Info("starting", "namespace", initConfig.Namespace, "Mode", mode, "Control Plane", initConfig.EnableControlPlane, "Services", initConfig.EnableServices)

		// End if nothing is enabled
		if !initConfig.EnableServices && !initConfig.EnableControlPlane {
			return fmt.Errorf("no features are enabled")
		}

		if !initConfig.EnableARP && strings.Contains(initConfig.VIPSubnet, kubevip.Auto) {
			return fmt.Errorf("auto subnet discovery cannot be used outside ARP mode")
		}

		if strings.Contains(initConfig.VIPSubnet, kubevip.Auto) && initConfig.Address != "" {
			return fmt.Errorf("auto subnet discovery cannot be used if VIP address was provided")
		}

		// If we're using wireguard then all traffic goes through the wg0 interface
		if initConfig.EnableWireguard {
			if initConfig.Interface == "" {
				// Set the vip interface to the wireguard interface
				initConfig.Interface = "wg0"
			}

			log.Info("configuring Wireguard networking")
			l, err := netlink.LinkByName(initConfig.Interface)
			if err != nil {
				if strings.Contains(err.Error(), "Link not found") {
					log.Warn("attempting to create wireguard interface", "interface not found", initConfig.Interface)
					err = netlink.LinkAdd(&netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: initConfig.Interface}})
					if err != nil {
						return fmt.Errorf("adding link: %w", err)
					}
					l, err = netlink.LinkByName(initConfig.Interface)
					if err != nil {
						return fmt.Errorf("finding link: %w", err)
					}
				}
			}
			err = netlink.LinkSetUp(l)
			if err != nil {
				return fmt.Errorf("setting link UP: %w", err)
			}

		} else { // if we're not using Wireguard then we'll need to use an actual interface
			// Check if the interface needs auto-detecting
			if initConfig.Interface == "" {
				log.Info("No interface is specified for VIP in config, auto-detecting default Interface")
				defaultIF, err := vip.GetDefaultGatewayInterface()
				if err != nil {
					_ = cmd.Help()
					return fmt.Errorf("detecting interface: %w", err)
				}
				initConfig.Interface = defaultIF.Name
				log.Info("kube-vip bind", "interface", initConfig.Interface)

				wg.Go(func() {
					if err := vip.MonitorDefaultInterface(ctx, defaultIF); err != nil {
						log.Error("interface monitor", "err", err)
						cancel(err)
					}
				})
			}
		}
		// Perform a check on the state of the interface
		if err := initConfig.CheckInterface(); err != nil {
			return fmt.Errorf("checking interface: %w", err)
		}

		// User Environment variables as an option to make manifest clearer
		envConfigMap := os.Getenv("vip_configmap")
		if envConfigMap != "" {
			configMap = envConfigMap
		}

		// Define the new service manager
		mgr, err := manager.New(ctx, configMap, &initConfig)
		if err != nil {
			return fmt.Errorf("new manager: %w", err)
		}

		// Label metrics after the call to manager.New, as it may modify the node name
		// if it was not set in the configuration.
		metrics.BuildInfo.WithLabelValues(Release.Version, Release.Build, initConfig.NodeName).Set(1)

		// Start the service manager, this will watch the config Map and construct kube-vip services for it
		err = mgr.Start(ctx)
		if err != nil {
			return fmt.Errorf("start manager: %w", err)
		}
		return nil
	},
}

// loadRuntimeConfig applies defaults < file < environment < explicitly changed
// flags. Flag values are captured before lower-priority sources mutate their
// bound fields and then restored through pflag's normal parsers.
func loadRuntimeConfig(cmd *cobra.Command) error {
	changed := map[string]string{}
	changedSlices := map[string][]string{}
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if value, ok := flag.Value.(pflag.SliceValue); ok {
			changedSlices[flag.Name] = slices.Clone(value.GetSlice())
			return
		}
		changed[flag.Name] = flag.Value.String()
	})

	configPath := initConfig.ConfigFile
	if value, ok := os.LookupEnv("config_file"); ok {
		configPath = value
	}
	if value, ok := changed["config-file"]; ok {
		configPath = value
	}
	if configPath != "" {
		if _, flagSet := changed["dhcpMode"]; !flagSet {
			if _, envSet := os.LookupEnv("vip_dhcp_mode"); !envSet {
				initConfig.DHCPMode = ""
			}
		}
		if err := kubevip.MergeConfigFromFile(&initConfig, configPath); err != nil {
			return fmt.Errorf("loading config file: %w", err)
		}
	}
	if err := kubevip.ParseEnvironment(&initConfig); err != nil {
		return fmt.Errorf("parsing environment: %w", err)
	}
	for name, value := range changed {
		if err := cmd.Flags().Set(name, value); err != nil {
			return fmt.Errorf("restoring --%s: %w", name, err)
		}
	}
	for name, value := range changedSlices {
		flag := cmd.Flags().Lookup(name)
		if err := flag.Value.(pflag.SliceValue).Replace(value); err != nil {
			return fmt.Errorf("restoring --%s: %w", name, err)
		}
	}
	changedBGPPeers, bgpPeersChanged := changedSlices["bgppeers"]
	if bgpPeersChanged && strings.Join(changedBGPPeers, "") == "" {
		initConfig.BGPPeers = changedBGPPeers
		initConfig.BGPConfig.Peers = nil
	} else if bgpPeersChanged {
		initConfig.BGPPeers = changedBGPPeers
		peers, err := kubevip.ParseBGPPeerConfig(strings.Join(initConfig.BGPPeers, ","))
		if err != nil {
			return fmt.Errorf("parsing --bgppeers: %w", err)
		}
		initConfig.BGPConfig.Peers = peers
	}
	if initConfig.BGPPeerConfig.Address != "" {
		initConfig.BGPConfig.Peers = []kubevip.BGPPeer{initConfig.BGPPeerConfig}
	}
	initConfig.ConfigFile = configPath
	return nil
}

func GenerateCidrRange(address string, dnsMode string) (string, error) {
	var cidrs []string

	addresses := strings.Split(address, ",")
	for _, a := range addresses {
		ip := net.ParseIP(a)
		if ip == nil {
			// we probably are a DNS name
			ips, err := utils.LookupHost(a, dnsMode, true)
			if len(ips) == 0 || err != nil {
				return "", fmt.Errorf("invalid IP address: %s from [%s], %v", a, address, err)
			}
			for _, addr := range ips {
				ip = net.ParseIP(addr)
				if ip.To4() != nil {
					cidrs = append(cidrs, strconv.Itoa(vip.DefaultMaskIPv4))
				} else {
					cidrs = append(cidrs, strconv.Itoa(vip.DefaultMaskIPv6))
				}
			}
		} else {
			if ip.To4() != nil {
				cidrs = append(cidrs, strconv.Itoa(vip.DefaultMaskIPv4))
			} else {
				cidrs = append(cidrs, strconv.Itoa(vip.DefaultMaskIPv6))
			}
		}
	}
	// compact as DNS could have a lot of addresses
	slices.Sort(cidrs)
	cidrs = slices.Compact(cidrs)
	slices.Reverse(cidrs)
	return strings.Join(cidrs, ","), nil
}
