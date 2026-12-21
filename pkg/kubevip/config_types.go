package kubevip

// Config defines all of the settings for the Kube-Vip Pod
type Config struct {
	// Logging, settings
	Logging int32 `yaml:"logging"`
	// LogFormat selects text (the default) or JSON log output.
	LogFormat string `yaml:"logFormat"`
	// LogTimestampFormat selects RFC3339 (the default) or Unix milliseconds in JSON logs.
	LogTimestampFormat string `yaml:"logTimestampFormat"`

	// EnableARP, will use ARP to advertise the VIP address
	EnableARP bool `yaml:"enableARP"`

	// EnableBGP, will use BGP to advertise the VIP address
	EnableBGP bool `yaml:"enableBGP"`

	// BGPAttachIPToInterface assigns BGP-advertised service VIPs to the configured interface
	BGPAttachIPToInterface bool `yaml:"bgpAttachIPToInterface"`

	// EnableWireguard, will use wireguard to advertise the VIP address
	EnableWireguard bool `yaml:"enableWireguard"`

	// EnableRoutingTable, will use the routing table to advertise the VIP address
	EnableRoutingTable bool `yaml:"enableRoutingTable"`

	// EnableControlPlane, will enable the control plane functionality (used for hybrid behaviour)
	EnableControlPlane bool `yaml:"enableControlPlane"`

	// DetectControlPlane, will attempt to find the control plane from loopback (127.0.0.1)
	DetectControlPlane bool `yaml:"detectControlPlane"`

	// KubernetesAddr，is the address of the Kubernetes API server on this machine
	KubernetesAddr string `yaml:"kubernetesAddr"`

	// EnableServices, will enable the services functionality (used for hybrid behaviour)
	EnableServices bool `yaml:"enableServices"`

	// EnableServicesElection, will enable leaderElection per service
	EnableServicesElection bool `yaml:"enableServicesElection"`

	// EnableServicesElectionPlacement makes the instances agree on which node takes a Service
	// Lease that nobody holds: the candidate leading the fewest Leases. Kubernetes election only.
	EnableServicesElectionPlacement bool `yaml:"enableServicesElectionPlacement"`

	// EnableNodeLabeling, will enable node labeling as it becomes leader
	EnableNodeLabeling bool `yaml:"enableNodeLabeling"`

	// LoadBalancerClassOnly, will enable load balancing only for services with LoadBalancerClass set to "kube-vip.io/kube-vip-class"
	LoadBalancerClassOnly bool `yaml:"lbClassOnly"`

	// LoadBalancerClassName, will limit the load balancing services to services with LoadBalancerClass set to this value
	LoadBalancerClassName string `yaml:"lbClassName"`

	// LoadBalancerClassLegacyHandling, will enable legacy loadbalancer class handling which does not force service loadbalancer class and kube-vip's loadbalancer class to be the same.
	LoadBalancerClassLegacyHandling bool `yaml:"lbClassNameLegacyHandling"`

	// EnableServiceSecurity, will enable the use of iptables to secure services
	EnableServiceSecurity bool `yaml:"EnableServiceSecurity"`

	// ArpBroadcastRate, defines how often kube-vip will update the network about updates to the network
	ArpBroadcastRate int64 `yaml:"arpBroadcastRate"`

	// PreserveVIPOnLeadershipLoss, if true, VIP addresses will remain on interface when leadership is lost (only ARP/NDP broadcasting stops)
	// If false, VIP addresses are deleted on leadership loss (legacy behavior)
	PreserveVIPOnLeadershipLoss bool `yaml:"preserveVipOnLeadershipLoss"`

	// LoseLeadership enables leadership loss if VIP interface(physical) is down
	LoseLeadership bool `yaml:"loseLeadership"`

	// LoseLeadershipTimeoutSeconds defines the timeout after which interface will be considered down. Default is 30s
	LoseLeadershipTimeoutSeconds int `yaml:"loseLeadershipTimeoutSeconds"`

	// Annotations will define if we're going to wait and lookup configuration from Kubernetes node annotations
	Annotations string `yaml:"annotations"`

	// LeaderElectionType defines the backend to run the leader election: kubernetes or etcd. Defaults to kubernetes.
	// Etcd doesn't support load balancer mode (EnableLoadBalancer=true) or any other feature that depends on the kube-api server.
	LeaderElectionType string `yaml:"leaderElectionType"`

	// KubernetesLeaderElection defines the settings around Kubernetes KubernetesLeaderElection
	KubernetesLeaderElection `yaml:",inline"`

	// Etcd defines all the settings for the etcd client.
	Etcd Etcd `yaml:"etcd"`

	// AddPeersAsBackends, this will automatically add RAFT peers as backends to a loadbalancer
	AddPeersAsBackends bool `yaml:"-"`

	// VIP is the Virtual IP address exposed for the cluster (TODO: deprecate)
	VIP string `yaml:"vip"`

	// VipSubnet is the Subnet that is applied to the VIP
	VIPSubnet string `yaml:"vipSubnet"`

	// Address is the IP or DNS Name to use as a VirtualIP
	Address string `yaml:"address"`

	// Listen port for the VirtualIP
	Port uint16 `yaml:"port"`

	// Namespace will define which namespace the control plane pods will run in
	Namespace string `yaml:"namespace"`

	// InstanceName identifies this kube-vip deployment when naming host-global resources.
	InstanceName string `yaml:"instanceName"`

	// Namespace will define which namespace the control plane pods will run in
	ServiceNamespace string `yaml:"serviceNamespace"`

	// use DDNS to allocate IP when Address is set to a DNS Name
	DDNS bool `yaml:"ddns"`

	// NodeName - used for matching node name from pod spec
	NodeName string `yaml:"leaseNodeName"`

	// SingleNode will start the cluster as a single Node (Raft disabled)
	SingleNode bool `yaml:"-"`

	// StartAsLeader, this will start this node as the leader before other nodes connect
	StartAsLeader bool `yaml:"-"`

	// Interface is the network interface to bind to (default: First Adapter)
	Interface string `yaml:"interface,omitempty"`

	// ServicesInterface is the network interface to bind to for services (optional)
	ServicesInterface string `yaml:"servicesInterface,omitempty"`

	// AllowInterfaceNotUp allows kube-vip to start even when the interface is not up
	AllowInterfaceNotUp bool `yaml:"allowInterfaceNotUp,omitempty"`

	// EnableLoadBalancer, provides the flexibility to make the load-balancer optional
	EnableLoadBalancer bool `yaml:"enableLoadBalancer"`

	// Listen port for the IPVS Service
	LoadBalancerPort uint16 `yaml:"lbPort"`

	// Forwarding method for the IPVS Service
	LoadBalancerForwardingMethod string `yaml:"lbForwardingMethod"`

	// Routing Table ID for when using routing table mode
	RoutingTableID int `yaml:"routingTableID"`

	// Routing Table Type, what sort of route should be added to the routing table
	RoutingTableType int `yaml:"routingTableType"`

	// Routing Protocol, value that will be used as protocol when creating routes
	RoutingProtocol int `yaml:"routingProtocol"`

	// Clean routing table of redundant routes on start
	CleanRoutingTable bool `yaml:"cleanRoutingTable"`

	// Skip Duplicate Address Detection when adding the VIP address (IFA_F_NODAD)
	SkipDAD bool `yaml:"skipDAD"`

	// BGP Configuration
	BGPConfig     BGPConfig `yaml:"bgpConfig"`
	BGPPeerConfig BGPPeer   `yaml:"bgpPeerConfig"`
	BGPPeers      []string  `yaml:"-"`

	// ControlPlaneHealthCheck configures HTTP polling of the control plane.
	// Failed checks trigger BGP route withdrawal or ARP leadership loss.
	ControlPlaneHealthCheck HealthCheck `yaml:"controlPlaneHealthCheck,omitempty"`

	// LoadBalancers are the various services we can load balance over
	LoadBalancers []LoadBalancer `yaml:"-"`

	// The hostport used to expose Prometheus metrics over an HTTP server
	PrometheusHTTPServer string `yaml:"prometheusHTTPServer,omitempty"`

	// EnablePprof exposes the net/http/pprof profiling endpoints (debug only).
	// They are unauthenticated, so this is off by default.
	EnablePprof bool `yaml:"enablePprof,omitempty"`

	// The hostport used to expose the pprof endpoints, separate from the
	// metrics server so profiling can stay on loopback while metrics remain
	// scrapable. Only used when EnablePprof is set.
	PprofHTTPServer string `yaml:"pprofHTTPServer,omitempty"`

	// Egress configuration

	// EgressPodCidr, this contains the pod cidr range to ignore Egress
	EgressPodCidr string `yaml:"egressPodCidr"`

	// EgressServiceCidr, this contains the service cidr range to ignore
	EgressServiceCidr string `yaml:"egressServiceCidr"`

	// EnableInternalSNAT, this will enable the internal SNAT rule that kube-vip adds to the egress chain
	EnableInternalSNAT bool `yaml:"enableInternalSNAT"`

	// EgressWithNftables, this will use the iptables-nftables OVER iptables
	EgressWithNftables bool `yaml:"egressWithNftables"`

	// EgressVerificationInterval is the interval in seconds between native SNAT rule checks.
	// Zero uses DefaultEgressVerificationInterval.
	EgressVerificationInterval uint32 `yaml:"egressVerificationInterval,omitempty"`

	// ServicesLeaseName, this will set the lease name for services leader in arp mode
	ServicesLeaseName string `yaml:"servicesLeaseName"`

	// K8sConfigFile, this is the path to the config file used to speak with the API server
	K8sConfigFile string `yaml:"k8sConfigFile"`

	// DNSMode, this will set the mode DSN lookup will be performed (first, ipv4, ipv6, dual)
	DNSMode string `json:"dnsDualStackMode" yaml:"dnsDualStackMode"`

	// IsDualStack reports if service is DualStack.
	IsDualStack bool `yaml:"-"`

	// RequireDualStack defines if DualStack is required for the service. Based on service's Spec.ipFamilyPolicy field.
	RequireDualStack bool `yaml:"-"`

	// DNSMode, this will set the mode DHCP lookup will be performed for DDNS (ipv4, ipv6, dual). By default will be the same as DNSMode.
	// If DNSMode is 'first', IPv4 will be used.
	DHCPMode string `json:"dhcpDualStackMode" yaml:"dhcpDualStackMode"`

	// DisableServiceUpdates, if true, kube-vip will only advertise service, but it will not update service's Status.LoadBalancer.Ingress slice
	DisableServiceUpdates bool `yaml:"disableServiceUpdates"`

	// EnableEndpoints, if enabled, Endpoints will be used instead of EndpointSlices
	EnableEndpoints bool `yaml:"enableEndpoints"`

	// MirrorDestInterface is the network interface where all traffics that go through service interface
	// will be mirrored to. If ServicesInterface is not set, fall back to Interface.
	// + optional
	MirrorDestInterface string `yaml:"mirrorDestInterface"`

	// IptablesBackend iptables backend, can be specified as `nft` or `legacy`. If not set, it defaults to automatic detection.
	IptablesBackend string `yaml:"iptablesBackend"`

	// BackendHealthCheckInterval Interval in seconds for checking backend health.
	BackendHealthCheckInterval int `yaml:"backendHealthCheckInterval"`

	// LoInterfaceGlobalScope, if true will set global scope when using the lo interface, otherwise a host scope will be used
	LoInterfaceGlobalScope bool `yaml:"loInterfaceGlobalScope"`

	// HealthCheckPort, if non-zero then will enable the healthcheck to return ok on this port
	HealthCheckPort int `yaml:"healthCheckPort"`

	// EnableUPNP, enables UPNP functions
	EnableUPNP bool `yaml:"enableUPNP"`

	// EgressClean, enables egress cleaning on Kube-vip's start
	EgressClean bool `yaml:"egressClean"`

	// ConfigFile defines the path to a JSON/YAML configuration file
	ConfigFile string `yaml:"-"`

	// DHCPBackoffAttempts defines how many times will DHCP client try to obtain address (unlimited when 0)
	DHCPBackoffAttempts uint `yaml:"dhcpBackoffAttempts"`

	// DebounceTime defines how long will event debouncer wait for the events to arrive
	DebounceTime string `yaml:"debounceTime"`

	// PerServiceElectionOnDemand will enable kube-vip to handle services with per-service election when annotation is used
	PerServiceElectionOnDemand bool `yaml:"perServiceElectionOnDemand"`
}

// KubernetesLeaderElection defines all of the settings for Kubernetes KubernetesLeaderElection
type KubernetesLeaderElection struct {
	// EnableLeaderElection will use the Kubernetes leader election algorithm
	EnableLeaderElection bool `yaml:"enableLeaderElection"`

	// LeaseName - name of the lease for leader election
	LeaseName string `yaml:"leaseName"`

	// Lease Duration - length of time a lease can be held for
	LeaseDuration int `yaml:"leaseDuration"`

	// RenewDeadline - length of time a host can attempt to renew its lease
	RenewDeadline int `yaml:"renewDeadline"`

	// RetryPeriod - length of time (in seconds) the LeaderElector clients should wait between tries of actions
	RetryPeriod int `yaml:"retryPeriod"`

	// LeaseAnnotations - annotations which will be given to the lease object
	LeaseAnnotations map[string]string `yaml:"leaseAnnotations"`
}

// Etcd defines all the settings for the etcd client.
type Etcd struct {
	CAFile         string   `yaml:"caFile"`
	ClientCertFile string   `yaml:"clientCertFile"`
	ClientKeyFile  string   `yaml:"clientKeyFile"`
	Endpoints      []string `yaml:"endpoints"`
}

const (
	DefaultControlPlaneHealthCheckPeriodSeconds    = 5
	DefaultControlPlaneHealthCheckFailureThreshold = 3
)

// HealthCheck defines HTTP health-check settings for control-plane polling.
type HealthCheck struct {
	// Address is the URL to poll to check the health of the control plane.
	Address string `yaml:"address"`
	// PeriodSeconds is the interval in seconds between health checks.
	PeriodSeconds int `yaml:"periodSeconds"`
	// TimeoutSeconds is the timeout per health check request. If a request takes longer
	// than this timeout, the health check is considered failed.
	TimeoutSeconds int `yaml:"timeoutSeconds"`
	// FailureThreshold is the number of consecutive failures before
	// BGP route withdrawal or ARP leadership loss.
	FailureThreshold int `yaml:"failureThreshold"`
	// CAPath is the CA certificate path used for TLS verification when Address is an HTTPS URL.
	CAPath string `yaml:"caPath"`
	// ClientCertPath is an optional PEM-encoded client certificate used to authenticate HTTPS health checks.
	ClientCertPath string `yaml:"clientCertPath"`
	// ClientKeyPath is the PEM-encoded private key paired with ClientCertPath.
	ClientKeyPath string `yaml:"clientKeyPath"`
	// GateVIP adds the VIP to the interface only while the health check passes, instead of at
	// startup. Only supported with BGP, an IP address VIP and without leader election. Address
	// must reach the local control plane without going through the VIP (for example
	// https://localhost:6443/livez).
	GateVIP bool `yaml:"gateVIP"`
}

// LoadBalancer contains the configuration of a load balancing instance
type LoadBalancer struct {
	// Name of a LoadBalancer
	Name string `yaml:"name"`

	// Ports exposed by a LoadBalancer
	Ports []Port `yaml:"ports"`

	// BindToVip will bind the load balancer port to the VIP itself
	BindToVip bool `yaml:"bindToVip"`

	// Forwarding method of LoadBalancer, either Local, Tunnel, DirectRoute or Bypass
	ForwardingMethod string `yaml:"forwardingMethod"`
}

type Port struct {
	// Type of LoadBalancer, either TCP or UDP
	Type string `yaml:"type"`

	// Listening frontend port of this LoadBalancer instance
	Port int `yaml:"port"`
}
