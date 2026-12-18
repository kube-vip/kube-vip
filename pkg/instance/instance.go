package instance

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	log "log/slog"

	"github.com/vishvananda/netlink"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kube-vip/kube-vip/pkg/arp"
	"github.com/kube-vip/kube-vip/pkg/cluster"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/networkinterface"
	"github.com/kube-vip/kube-vip/pkg/node"
	"github.com/kube-vip/kube-vip/pkg/route"
	"github.com/kube-vip/kube-vip/pkg/sysctl"
	"github.com/kube-vip/kube-vip/pkg/utils"
	"github.com/kube-vip/kube-vip/pkg/vip"
)

// Instance defines an instance of everything needed to manage vips
type Instance struct {
	// Virtual IP / Load Balancer configuration
	VIPConfigs []*kubevip.Config

	// cluster instances
	Clusters []*cluster.Cluster

	// Service uses DHCP
	IsDHCPv4            bool
	IsDHCPv6            bool
	DHCPInterface       string
	DHCPInterfaceHwaddr string
	DHCPInterfaceIP     string
	DHCPInterfaceIPv4   string
	DHCPInterfaceIPv6   string
	DHCPHostname        string
	DHCPv4Client        vip.DHCPClient
	DHCPv6Client        vip.DHCPClient
	macvlanName         string
	dhcpBroadcast       bool
	dhcpVendorClass     string
	dhcpEnterpriseNum   uint32
	dhcpInterfaceOwned  atomic.Bool

	// Service use Vlan
	IsVLAN        bool
	VLANInterface string
	vlanOwned     atomic.Bool

	// External Gateway IP the service is forwarded from
	UPNPGatewayIPs []string

	// Kubernetes service mapping
	ServiceUID       types.UID
	ServiceAddresses []string
	ServiceSnapshot  *v1.Service
	cleanupInfo      *ServiceCleanupInfo

	// AddCalled determined that ActionAdd was already performed for the instance
	AddCalled bool

	// LabelAdded determined that node was labeled with
	// service-provided.kube-vip.io label
	LabelAdded bool
}

func (instance *Instance) UID() types.UID {
	return instance.ServiceUID
}

func (instance *Instance) Addresses() []string {
	if instance.ServiceAddresses != nil {
		return append([]string(nil), instance.ServiceAddresses...)
	}
	addresses, _ := FetchServiceAddresses(instance.ServiceSnapshot)
	return addresses
}

type ServiceCleanupInfo struct {
	Namespace             string
	Name                  string
	Lease                 string
	ExternalTrafficPolicy v1.ServiceExternalTrafficPolicy
}

// CleanupInfo returns Service policy captured when the instance was created.
func (instance *Instance) CleanupInfo() (ServiceCleanupInfo, bool) {
	if instance == nil {
		return ServiceCleanupInfo{}, false
	}
	if instance.cleanupInfo != nil {
		return *instance.cleanupInfo, true
	}
	if instance.ServiceSnapshot == nil {
		return ServiceCleanupInfo{}, false
	}
	return serviceCleanupInfo(instance.ServiceSnapshot), true
}

func serviceCleanupInfo(service *v1.Service) ServiceCleanupInfo {
	return ServiceCleanupInfo{
		Namespace:             service.Namespace,
		Name:                  service.Name,
		Lease:                 service.Annotations[kubevip.ServiceLease],
		ExternalTrafficPolicy: service.Spec.ExternalTrafficPolicy,
	}
}

type Port struct {
	Port uint16
	Type string
}

func NewInstance(ctx context.Context, svc *v1.Service, config *kubevip.Config,
	intfMgr *networkinterface.Manager, arpMgr *arp.Manager, routeMgr *route.Manager,
	nodeLabelMgr node.Labeler, wg *sync.WaitGroup) (*Instance, error) {
	instanceAddresses, instanceHostnames := FetchServiceAddresses(svc)
	log.Info("new instance", "namespace", svc.Namespace, "service", svc.Name, "addresses", instanceAddresses, "hostnames", instanceHostnames)

	cleanupInfo := serviceCleanupInfo(svc)
	instance := &Instance{
		ServiceUID:       svc.UID,
		ServiceAddresses: append([]string(nil), instanceAddresses...),
		ServiceSnapshot:  svc,
		cleanupInfo:      &cleanupInfo,
	}
	if err := instance.initialize(ctx, svc, config, intfMgr, arpMgr, routeMgr, nodeLabelMgr, wg, instanceAddresses, instanceHostnames); err != nil {
		return nil, errors.Join(err, instance.CleanupLinkAttachments())
	}
	return instance, nil
}

func (instance *Instance) initialize(ctx context.Context, svc *v1.Service, config *kubevip.Config,
	intfMgr *networkinterface.Manager, arpMgr *arp.Manager, routeMgr *route.Manager,
	nodeLabelMgr node.Labeler, wg *sync.WaitGroup, instanceAddresses, instanceHostnames []string) error {
	var newVips []*kubevip.Config
	// The VIP's datapath is programmed by whoever activates it. With
	// per-service election, on demand included, that is only the election
	// winner, which must then advertise the route itself.
	servicesElection := kubevip.UsesServiceElection(config, svc)
	var link netlink.Link
	var err error

	for _, address := range instanceAddresses {
		// Detect if we're using a specific interface for services
		var svcInterface string

		if config.EnableWireguard {
			// Tunnel ownership controls the real interface and VIP. The Service
			// network must also exist before acquisition and after release.
			svcInterface = "lo"
		} else {
			svcInterface = svc.Annotations[kubevip.ServiceVlan]
			if svcInterface != "" {
				parent, tag, err := utils.ParseVLANInterface(svcInterface)
				if err != nil {
					log.Error("failed to validate VLAN", "err", err)
				}

				if err := instance.addVLAN(parent, tag); err != nil {
					log.Error("failed to create VLAN", "err", err)
				}
			} else {
				// If no vlan defined use specific interface from annotation
				svcInterface = svc.Annotations[kubevip.ServiceInterface]
			}
		}

		if svcInterface == kubevip.Auto {
			link, err = autoFindInterface(address)
			if err != nil {
				log.Error("automatically discover network interface for annotated IP", "address", address, "err", err)
			} else {
				if link == nil {
					log.Error("automatically discover network interface for annotated IP address", "address", address)
				}
			}
			if link == nil {
				svcInterface = ""
			} else {
				svcInterface = getAutoInterfaceName(link, config.Interface)
			}
		}
		// If it is still blank then use the
		if svcInterface == "" {
			switch config.ServicesInterface {
			case kubevip.Auto:
				link, err = autoFindInterface(address)
				if err != nil {
					log.Error("failed to automatically discover network interface for address", "ip", address, "err", err, "interface", config.Interface)
				} else if link == nil {
					log.Error("failed to automatically discover network interface for address", "ip", address, "defaulting to", config.Interface)
				}
				svcInterface = getAutoInterfaceName(link, config.Interface)
			case "":
				svcInterface = config.Interface
			default:
				svcInterface = config.ServicesInterface
			}
		}

		if link == nil {
			if link, err = netlink.LinkByName(svcInterface); err != nil {
				return fmt.Errorf("failed to get interface %s: %w", svcInterface, err)
			}
			if link == nil {
				return fmt.Errorf("failed to get interface %s", svcInterface)
			}
		}

		cidrs := vip.Split(config.VIPSubnet)

		ipv4AutoSubnet := false
		ipv6AutoSubnet := false
		if cidrs[0] == kubevip.Auto {
			ipv4AutoSubnet = true
		}

		if len(cidrs) > 1 && cidrs[1] == kubevip.Auto {
			ipv6AutoSubnet = true
		}

		if (config.Address != "" || config.VIP != "") && (ipv4AutoSubnet || ipv6AutoSubnet) {
			return fmt.Errorf("auto subnet discovery cannot be used if VIP address was provided")
		}

		subnet := ""
		var err error
		if utils.IsIPv4(address) {
			if ipv4AutoSubnet {
				subnet, err = autoFindSubnet(link, address)
				if err != nil {
					return fmt.Errorf("failed to automatically find subnet for service %s/%s with IP address %s on interface %s: %w", svc.Namespace, svc.Name, address, svcInterface, err)
				}
			} else {
				if cidrs[0] != "" && cidrs[0] != kubevip.Auto {
					subnet = cidrs[0]
				} else {
					subnet = strconv.Itoa(vip.DefaultMaskIPv4)
				}
			}
		} else {
			if ipv6AutoSubnet {
				subnet, err = autoFindSubnet(link, address)
				if err != nil {
					return fmt.Errorf("failed to automatically find subnet for service %s/%s with IP address %s on interface %s: %w", svc.Namespace, svc.Name, address, svcInterface, err)
				}
			} else {
				if len(cidrs) > 1 && cidrs[1] != "" && cidrs[1] != kubevip.Auto {
					subnet = cidrs[1]
				} else {
					subnet = strconv.Itoa(vip.DefaultMaskIPv6)
				}
			}
		}

		// Generate new Virtual IP configuration
		newVips = append(newVips, &kubevip.Config{
			VIP:                    address,
			Interface:              svcInterface,
			SingleNode:             true,
			EnableARP:              config.EnableARP,
			EnableWireguard:        config.EnableWireguard,
			EnableBGP:              config.EnableBGP,
			BGPAttachIPToInterface: config.BGPAttachIPToInterface,
			VIPSubnet:              subnet,
			EnableRoutingTable:     config.EnableRoutingTable,
			RoutingTableID:         config.RoutingTableID,
			RoutingTableType:       config.RoutingTableType,
			RoutingProtocol:        config.RoutingProtocol,
			SkipDAD:                config.SkipDAD,
			ArpBroadcastRate:       config.ArpBroadcastRate,
			EnableServiceSecurity:  config.EnableServiceSecurity,
			DNSMode:                config.DNSMode,
			DHCPMode:               config.DHCPMode,
			DHCPBackoffAttempts:    config.DHCPBackoffAttempts,
			DisableServiceUpdates:  config.DisableServiceUpdates,
			EnableServicesElection: servicesElection,
			// cleanupVIPs reads this from the per-VIP config, so Service VIPs need it too.
			PreserveVIPOnLeadershipLoss: config.PreserveVIPOnLeadershipLoss,
			KubernetesLeaderElection: kubevip.KubernetesLeaderElection{
				EnableLeaderElection: config.EnableLeaderElection,
			},
		})
	}

	for _, hostname := range instanceHostnames {
		log.Info("hostname", "addr", hostname)
		// Detect if we're using a specific interface for services
		var svcInterface string

		if config.EnableWireguard {
			// Tunnel ownership controls the real interface and VIP. The Service
			// network must also exist before acquisition and after release.
			svcInterface = "lo"
		} else {
			svcInterface = svc.Annotations[kubevip.ServiceVlan]
			if svcInterface != "" {
				parent, tag, err := utils.ParseVLANInterface(svcInterface)
				if err != nil {
					log.Error("failed to validate VLAN", "err", err)
				}

				if err := instance.addVLAN(parent, tag); err != nil {
					log.Error("failed to create VLAN", "err", err)
				}
			} else {
				// If no vlan defined use specific interface from annotation
				svcInterface = svc.Annotations[kubevip.ServiceInterface]
			}
		}

		// If it is still blank then use the
		if svcInterface == "" {
			switch config.ServicesInterface {
			case "":
				svcInterface = config.Interface
			default:
				svcInterface = config.ServicesInterface
			}
		}

		if link == nil {
			if link, err = netlink.LinkByName(svcInterface); err != nil {
				return fmt.Errorf("failed to get interface %s: %w", svcInterface, err)
			}
			if link == nil {
				return fmt.Errorf("failed to get interface %s", svcInterface)
			}
		}

		// Generate new Virtual IP configuration
		newVips = append(newVips, &kubevip.Config{
			VIP:                    hostname,
			Interface:              svcInterface,
			SingleNode:             true,
			EnableARP:              config.EnableARP,
			EnableWireguard:        config.EnableWireguard,
			EnableBGP:              config.EnableBGP,
			BGPAttachIPToInterface: config.BGPAttachIPToInterface,
			VIPSubnet:              config.VIPSubnet,
			EnableRoutingTable:     config.EnableRoutingTable,
			RoutingTableID:         config.RoutingTableID,
			RoutingTableType:       config.RoutingTableType,
			RoutingProtocol:        config.RoutingProtocol,
			SkipDAD:                config.SkipDAD,
			ArpBroadcastRate:       config.ArpBroadcastRate,
			EnableServiceSecurity:  config.EnableServiceSecurity,
			DNSMode:                config.DNSMode,
			DHCPMode:               config.DHCPMode,
			DisableServiceUpdates:  config.DisableServiceUpdates,
			EnableServicesElection: servicesElection,
			KubernetesLeaderElection: kubevip.KubernetesLeaderElection{
				EnableLeaderElection: config.EnableLeaderElection,
			},
		})
	}

	if svc.Annotations != nil {
		instance.DHCPInterfaceHwaddr = svc.Annotations[kubevip.HwAddrKey]
		requestedIP := svc.Annotations[kubevip.RequestedIP]
		if requestedIP != "" {
			requestedIPs := strings.Split(requestedIP, ",")
			if len(requestedIPs) > 2 {
				return fmt.Errorf("annotation %q cannot request more than one IPv4 and one Ipv6 address", kubevip.RequestedIP)
			}
			for _, ip := range requestedIPs {
				netip := net.ParseIP(ip)
				if netip.To4() != nil {
					instance.DHCPInterfaceIPv4 = ip
				} else {
					instance.DHCPInterfaceIPv6 = ip
				}
			}
		}
		instance.DHCPHostname = svc.Annotations[kubevip.LoadbalancerHostname]
		instance.macvlanName = svc.Annotations[kubevip.MacvlanName]
		instance.dhcpBroadcast = svc.Annotations[kubevip.DHCPBroadcast] == "true"
		instance.dhcpVendorClass = svc.Annotations[kubevip.DHCPVendorClass]
		// DHCP option lengths are encoded in a single byte
		if len(instance.dhcpVendorClass) > 255 {
			return fmt.Errorf("annotation %q cannot be longer than 255 bytes", kubevip.DHCPVendorClass)
		}
		if enterpriseNumber := svc.Annotations[kubevip.DHCPVendorClassEnterpriseNumber]; enterpriseNumber != "" {
			if instance.dhcpVendorClass == "" {
				return fmt.Errorf("annotation %q requires annotation %q", kubevip.DHCPVendorClassEnterpriseNumber, kubevip.DHCPVendorClass)
			}
			// IANA reserves enterprise number 0, so it also marks the number as unset
			number, err := strconv.ParseUint(enterpriseNumber, 10, 32)
			if err != nil || number == 0 {
				return fmt.Errorf("annotation %q must be an enterprise number between 1 and 4294967295, got %q", kubevip.DHCPVendorClassEnterpriseNumber, enterpriseNumber)
			}
			instance.dhcpEnterpriseNum = uint32(number)
		}
	}

	configPorts := make([]kubevip.Port, 0)
	for _, p := range svc.Spec.Ports {
		configPorts = append(configPorts, kubevip.Port{
			Type: string(p.Protocol),
			Port: int(p.Port),
		})
	}
	// Generate Load Balancer config
	newLB := kubevip.LoadBalancer{
		Name:      fmt.Sprintf("%s-load-balancer", svc.Name),
		Ports:     configPorts,
		BindToVip: true,
	}
	for _, vip := range newVips {
		// Add Load Balancer Configuration
		vip.LoadBalancers = append(vip.LoadBalancers, newLB)
	}
	// Create Add configuration to the new service
	instance.VIPConfigs = newVips

	// If this was purposely created with the address '0.0.0.0', or '::'
	// we will create a macvlan on the main interface and a DHCP client
	if len(instanceAddresses) > 2 && (slices.Contains(instanceAddresses, "0.0.0.0") || slices.Contains(instanceAddresses, "::")) {
		return fmt.Errorf("DHCP cannot be used if more than 2 addresses (one IPv4 and one IPv6) were specified")
	}
	for index := range instance.VIPConfigs {
		if instance.VIPConfigs[index].VIP == "0.0.0.0" {
			err := instance.startDHCP(ctx, index, config.DHCPBackoffAttempts, wg)
			if err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case err := <-instance.DHCPv4Client.ErrorChannel():
				return fmt.Errorf("error starting DHCPv4 for %s/%s: error: %s",
					instance.ServiceSnapshot.Namespace, instance.ServiceSnapshot.Name, err)
			case ip := <-instance.DHCPv4Client.IPChannel():
				instance.VIPConfigs[index].Interface = instance.DHCPInterface
				instance.VIPConfigs[index].VIP = ip
				instance.DHCPInterfaceIPv4 = ip
			}
		}
		if instance.VIPConfigs[index].VIP == "::" {
			err := instance.startDHCP(ctx, index, config.DHCPBackoffAttempts, wg)
			if err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case err := <-instance.DHCPv6Client.ErrorChannel():
				return fmt.Errorf("error starting DHCPv6 for %s/%s: error: %s",
					instance.ServiceSnapshot.Namespace, instance.ServiceSnapshot.Name, err)
			case ip := <-instance.DHCPv6Client.IPChannel():
				instance.VIPConfigs[index].Interface = instance.DHCPInterface
				instance.VIPConfigs[index].VIP = ip
				instance.DHCPInterfaceIPv6 = ip
			}
		}

		ddnsAnnotation, exists := svc.Annotations[kubevip.ServiceDDNS]

		if exists {
			instance.VIPConfigs[index].DDNS, err = strconv.ParseBool(ddnsAnnotation)
			if err != nil {
				log.Error("Failed to add service", "err", err)
				return err
			}
		}

		if len(svc.Spec.IPFamilies) > 0 {
			if len(svc.Spec.IPFamilies) > 1 {
				instance.VIPConfigs[index].DHCPMode = utils.DualFamily
				instance.VIPConfigs[index].DNSMode = utils.DualFamily
				switch *svc.Spec.IPFamilyPolicy {
				case v1.IPFamilyPolicyRequireDualStack:
					instance.VIPConfigs[index].IsDualStack = true
					instance.VIPConfigs[index].RequireDualStack = true
				case v1.IPFamilyPolicyPreferDualStack:
					instance.VIPConfigs[index].IsDualStack = true
					instance.VIPConfigs[index].RequireDualStack = false
				default:
					instance.VIPConfigs[index].IsDualStack = false
					instance.VIPConfigs[index].RequireDualStack = false
				}
			} else {
				if strings.EqualFold(string(svc.Spec.IPFamilies[0]), utils.IPv4Family) {
					instance.VIPConfigs[index].DHCPMode = strings.ToLower(utils.IPv4Family)
					instance.VIPConfigs[index].DNSMode = strings.ToLower(utils.IPv4Family)
				} else {
					instance.VIPConfigs[index].DHCPMode = strings.ToLower(utils.IPv6Family)
					instance.VIPConfigs[index].DNSMode = strings.ToLower(utils.IPv6Family)
				}
			}
		}

		instance.VIPConfigs[index].EgressWithNftables = config.EgressWithNftables

		c, err := cluster.InitCluster(instance.VIPConfigs[index], false, intfMgr, arpMgr, routeMgr, nodeLabelMgr)
		if err != nil {
			log.Error("failed to add service", "err", err)
			return err
		}

		for networkIndex := range c.Network {
			c.Network[networkIndex].SetServicePorts(svc)
		}

		instance.Clusters = append(instance.Clusters, c)
		log.Info("(svcs) adding VIP", "ip", instance.VIPConfigs[index].VIP, "interface", instance.VIPConfigs[index].Interface, "namespace", svc.Namespace, "name", svc.Name)
	}

	return nil
}

func autoFindInterface(ip string) (netlink.Link, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("failed to list network interfaces: %w", err)
	}

	address := net.ParseIP(ip)

	family := netlink.FAMILY_V4

	if address.To4() == nil {
		family = netlink.FAMILY_V6
	}

	for _, link := range links {
		addr, err := netlink.AddrList(link, family)
		if err != nil {
			return nil, fmt.Errorf("failed to get IP addresses for interface %s: %w", link.Attrs().Name, err)
		}
		for _, a := range addr {
			if a.IPNet.Contains(address) {
				return link, nil
			}
		}
	}

	return nil, nil
}

func autoFindSubnet(link netlink.Link, ip string) (string, error) {
	address := net.ParseIP(ip)

	family := netlink.FAMILY_V4
	if address.To4() == nil {
		family = netlink.FAMILY_V6
	}

	addr, err := netlink.AddrList(link, family)
	if err != nil {
		return "", fmt.Errorf("failed to get IP addresses for interface %s: %w", link.Attrs().Name, err)
	}
	for _, a := range addr {
		if a.IPNet.Contains(address) {
			m, _ := a.IPNet.Mask.Size()
			return strconv.Itoa(m), nil
		}
	}
	return "", fmt.Errorf("failed to find suitable subnet for address %s", ip)
}

func getAutoInterfaceName(link netlink.Link, defaultInterface string) string {
	if link == nil {
		return defaultInterface
	}
	return link.Attrs().Name
}

func (instance *Instance) addVLAN(parentInterface string, tag int) error {
	interfaceName := fmt.Sprintf("%s.%d", parentInterface, tag)
	parent, err := netlink.LinkByName(parentInterface)
	if err != nil {
		return fmt.Errorf("finding VLAN parent interface %s: %w", parentInterface, err)
	}
	iface, err := netlink.LinkByName(interfaceName)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("finding VLAN interface %s: %w", interfaceName, err)
		}

		log.Info("Creating new VLAN interface", "interface", interfaceName)

		vlan := &netlink.Vlan{
			LinkAttrs: netlink.LinkAttrs{
				Name:        interfaceName,
				ParentIndex: parent.Attrs().Index,
			},
			VlanId:       tag,
			VlanProtocol: netlink.VLAN_PROTOCOL_8021Q,
		}

		err = netlink.LinkAdd(vlan)
		if err != nil {
			return fmt.Errorf("could not add VLAN %s: %v", interfaceName, err)
		}
		instance.vlanOwned.Store(true)

		err = netlink.LinkSetUp(vlan)
		if err != nil {
			return fmt.Errorf("could not bring up VLAN interface [%s] : %v", interfaceName, err)
		}

		_, err = net.InterfaceByName(interfaceName)
		if err != nil {
			return fmt.Errorf("error finding new VLAN interface by name [%v]", err)
		}
	} else {
		log.Info("Using existing VLAN interface", "interface", interfaceName)

		if err := utils.ValidateVLANInterface(iface, parent, tag); err != nil {
			return err
		}
	}

	instance.VLANInterface = interfaceName
	instance.IsVLAN = true

	return nil
}

// CleanupLinkAttachments stops this instance's DHCP clients and removes only
// VLAN or macvlan links created by this instance that are not used by a
// remaining Service instance.
func (instance *Instance) CleanupLinkAttachments(remaining ...*Instance) error {
	var errs []error
	if instance.DHCPv4Client != nil {
		instance.DHCPv4Client.Stop()
	}
	if instance.DHCPv6Client != nil {
		instance.DHCPv6Client.Stop()
	}
	if instance.dhcpInterfaceOwned.Load() {
		if transferLinkAttachmentOwnership(instance.DHCPInterface, remaining, false) {
			instance.dhcpInterfaceOwned.Store(false)
		} else if err := deleteOwnedLink(instance.DHCPInterface, "DHCP"); err != nil {
			errs = append(errs, err)
		} else {
			instance.dhcpInterfaceOwned.Store(false)
		}
	}
	if instance.vlanOwned.Load() {
		if transferLinkAttachmentOwnership(instance.VLANInterface, remaining, true) {
			instance.vlanOwned.Store(false)
		} else if err := deleteOwnedLink(instance.VLANInterface, "VLAN"); err != nil {
			errs = append(errs, err)
		} else {
			instance.vlanOwned.Store(false)
		}
	}
	return errors.Join(errs...)
}

func transferLinkAttachmentOwnership(name string, instances []*Instance, vlan bool) bool {
	if name == "" {
		return false
	}
	for _, instance := range instances {
		if instance == nil {
			continue
		}
		if vlan && instance.IsVLAN && instance.VLANInterface == name {
			instance.vlanOwned.Store(true)
			return true
		}
		if !vlan && (instance.IsDHCPv4 || instance.IsDHCPv6) && instance.DHCPInterface == name {
			instance.dhcpInterfaceOwned.Store(true)
			return true
		}
	}
	return false
}

func deleteOwnedLink(name, kind string) error {
	if name == "" {
		return nil
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return fmt.Errorf("find %s interface %q: %w", kind, name, err)
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("delete %s interface %q: %w", kind, name, err)
	}
	return nil
}

func (instance *Instance) startDHCP(ctx context.Context, index int, backoffAttempts uint, wg *sync.WaitGroup) error {
	if len(instance.VIPConfigs) > 2 {
		return fmt.Errorf("DHCP can be used with 2 VIP config maximally, got: %v", len(instance.VIPConfigs))
	}
	parent, err := netlink.LinkByName(instance.VIPConfigs[index].Interface)
	if err != nil {
		return fmt.Errorf("error finding VIP Interface, for building DHCP Link : %v", err)
	}

	interfaceName := instance.macvlanName

	if interfaceName == "" {
		// Generate name from UID
		interfaceName = fmt.Sprintf("vip-%s", instance.UID()[0:8])
	}

	// Check if the interface exists first - delete stale interface from previous leader
	iface, err := net.InterfaceByName(interfaceName)
	if err == nil {
		log.Info("stale macvlan interface exists, removing before creating new one", "interface", interfaceName)
		link, err := netlink.LinkByName(interfaceName)
		if err != nil {
			return fmt.Errorf("find existing DHCP interface %q: %w", interfaceName, err)
		}
		if err := netlink.LinkDel(link); err != nil {
			return fmt.Errorf("delete stale DHCP interface %q: %w", interfaceName, err)
		}
		iface = nil
	}
	if iface == nil {
		log.Info("creating new macvlan interface for DHCP", "interface", interfaceName)

		var hwaddr net.HardwareAddr
		if instance.DHCPInterfaceHwaddr != "" {
			hwaddr, err = net.ParseMAC(instance.DHCPInterfaceHwaddr)
			if err != nil {
				return err
			}
		} else {
			hwaddr, err = net.ParseMAC(vip.GenerateMac())
			if err != nil {
				return err
			}
		}

		log.Info("new macvlan interface", "interface", interfaceName, "hardware address", hwaddr.String())
		mac := &netlink.Macvlan{
			LinkAttrs: netlink.LinkAttrs{
				Name:         interfaceName,
				ParentIndex:  parent.Attrs().Index,
				HardwareAddr: hwaddr,
			},
			Mode: netlink.MACVLAN_MODE_DEFAULT,
		}

		err = netlink.LinkAdd(mac)
		if err != nil {
			return fmt.Errorf("could not add %s: %v", interfaceName, err)
		}
		instance.dhcpInterfaceOwned.Store(true)

		err = netlink.LinkSetUp(mac)
		if err != nil {
			return fmt.Errorf("could not bring up interface [%s] : %v", interfaceName, err)
		}

		iface, err = net.InterfaceByName(interfaceName)
		if err != nil {
			return fmt.Errorf("error finding new DHCP interface by name [%v]", err)
		}
	} else {
		log.Info("Using existing macvlan interface for DHCP", "interface", interfaceName)
	}
	if len(iface.HardwareAddr) == 0 {
		return fmt.Errorf("DHCP interface %q has no hardware address", interfaceName)
	}

	var initRebootFlag bool
	ip := net.ParseIP(instance.VIPConfigs[index].VIP)

	var client vip.DHCPClient
	if ip.To4() != nil {
		// Default rp_filter setting (https://github.com/kube-vip/kube-vip/issues/1170)
		rpfilterSetting := "0"

		// Check if we need to set an override rp_filter value for the interface
		if instance.ServiceSnapshot.Annotations[kubevip.RPFilter] != "" {
			// Check the rp_filter value
			rpFilter, err := strconv.Atoi(instance.ServiceSnapshot.Annotations[kubevip.RPFilter])
			if err != nil {
				log.Error("[DHCP] unable to process rp_filter", "value", rpFilter)
			} else {
				if rpFilter >= 0 && rpFilter < 3 { // Ensure the value is 0,1,2
					rpfilterSetting = instance.ServiceSnapshot.Annotations[kubevip.RPFilter]
				} else {
					log.Error("[DHCP] rp_filter value not within range 0-2", "value", rpFilter)
				}
			}
		}

		err = sysctl.WriteProcSys("/proc/sys/net/ipv4/conf/"+interfaceName+"/rp_filter", rpfilterSetting)
		if err != nil {
			log.Error("[DHCP] unable to write rp_filter", "value", rpfilterSetting, "err", err)
		}

		if instance.DHCPInterfaceIPv4 != "" {
			initRebootFlag = true
		}

		client = vip.NewDHCPv4Client(iface, initRebootFlag, instance.DHCPInterfaceIPv4, backoffAttempts, instance.dhcpBroadcast).
			WithVendorClass(instance.dhcpVendorClass)

		// Add the client so that we can call it to stop function
		instance.DHCPv4Client = client

		// Set that DHCPv4 is enabled
		instance.IsDHCPv4 = true
	} else {
		if instance.DHCPInterfaceIPv6 != "" {
			initRebootFlag = true
		}

		dhcpv6Client, err := vip.NewDHCPv6Client(iface, parent, initRebootFlag, instance.DHCPInterfaceIPv6, backoffAttempts)
		if err != nil {
			return fmt.Errorf("unable to create client: %w", err)
		}

		if instance.dhcpVendorClass != "" {
			if instance.dhcpEnterpriseNum == 0 {
				log.Warn("[DHCP] no enterprise number set for the vendor class, ignoring it for DHCPv6", "interface", interfaceName, "annotation", kubevip.DHCPVendorClassEnterpriseNumber)
			} else {
				dhcpv6Client.WithVendorClass(instance.dhcpEnterpriseNum, instance.dhcpVendorClass)
			}
		}
		client = dhcpv6Client

		// Add the client so that we can call it to stop function
		instance.DHCPv6Client = client

		// Set that DHCPv6 is enabled
		instance.IsDHCPv6 = true
	}

	// Add hostname to dhcp client if annotated
	if instance.DHCPHostname != "" {
		log.Info("Hostname specified for dhcp lease", "interface", interfaceName, "hostname", instance.DHCPHostname)
		client.WithHostName(instance.DHCPHostname)
	}

	wg.Go(func() {
		if err := client.Start(ctx); err != nil {
			log.Error("[instance] DHCP client", "error", err)
			client.Stop()
		}
	})

	// Set the name of the interface so that it can be removed on Service deletion
	instance.DHCPInterface = interfaceName
	instance.DHCPInterfaceHwaddr = iface.HardwareAddr.String()

	return nil
}

// FetchLoadBalancerIngressAddresses tries to get the addresses from status.loadBalancerIP
func FetchLoadBalancerIngress(s *v1.Service) ([]string, []string) {
	// If the service has no status, return empty
	lbStatusAddresses := []string{}
	lbStatusHostnames := []string{}
	if len(s.Status.LoadBalancer.Ingress) == 0 {
		return lbStatusAddresses, lbStatusHostnames
	}

	for _, ingress := range s.Status.LoadBalancer.Ingress {
		if ingress.IP != "" {
			lbStatusAddresses = append(lbStatusAddresses, ingress.IP)
		}
		if ingress.Hostname != "" {
			lbStatusHostnames = append(lbStatusHostnames, ingress.Hostname)
		}
	}
	return lbStatusAddresses, lbStatusHostnames
}

// FetchServiceAddresses tries to get the addresses from annotations
// kube-vip.io/loadbalancerIPs, then from spec.loadbalancerIP
func FetchServiceAddresses(s *v1.Service) ([]string, []string) {
	annotationAvailable := false
	if s.Annotations != nil {

		if v, annotationAvailable := s.Annotations[kubevip.LoadbalancerIPAnnotation]; annotationAvailable {
			ips := strings.Split(v, ",")
			var trimmedIPs []string
			var trimmedHostnames []string
			for _, a := range ips {
				a = strings.TrimSpace(a)
				if a == "" {
					// skip empty entries, e.g. from a trailing comma
					continue
				}
				ip := net.ParseIP(a)
				if ip == nil {
					// this is probably a DNS name
					trimmedHostnames = append(trimmedHostnames, a)
				} else {
					trimmedIPs = append(trimmedIPs, ip.String())
				}
			}
			return trimmedIPs, trimmedHostnames
		}
	}

	lbStatusAddresses := []string{}
	lbStatusHostnames := []string{}
	if !annotationAvailable {
		lbStatusAddresses, lbStatusHostnames = FetchLoadBalancerIngress(s)
	}

	// Spec.LoadBalancerIP legacy handling
	// if the loadBalancerIP is different from Status.LoadBalancer.Ingress IPs
	// return the legacy LB as spec wins over status.
	if lbIP := net.ParseIP(s.Spec.LoadBalancerIP); lbIP != nil && len(lbStatusAddresses) > 0 {
		isLbIPv4 := utils.IsIPv4(s.Spec.LoadBalancerIP)
		for _, a := range lbStatusAddresses {
			if lbStatusIP := net.ParseIP(a); lbStatusIP != nil && utils.IsIPv4(a) == isLbIPv4 && !lbIP.Equal(lbStatusIP) {
				return []string{s.Spec.LoadBalancerIP}, []string{}
			}
		}
	}

	if len(lbStatusAddresses) > 0 || len(lbStatusHostnames) > 0 {
		return lbStatusAddresses, lbStatusHostnames
	}

	if s.Spec.LoadBalancerIP != "" {
		return []string{s.Spec.LoadBalancerIP}, []string{}
	}

	return []string{}, []string{}
}

func FindServiceInstance(svc *v1.Service, instances []*Instance) *Instance {
	log.Debug("finding service", "namespace", svc.Namespace, "name", svc.Name, "UID", svc.UID)
	for index := range instances {
		if instances[index].UID() == svc.UID {
			return instances[index]
		}
	}
	log.Debug("instance not found", "namespace", svc.Namespace, "name", svc.Name, "UID", svc.UID)
	return nil
}
