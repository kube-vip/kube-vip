package kubevip

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/kube-vip/kube-vip/pkg/utils"
	api "github.com/osrg/gobgp/v4/api"
	bgp "github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"github.com/osrg/gobgp/v4/pkg/packet/bmp"

	"github.com/vishvananda/netlink"
	"gopkg.in/yaml.v3"
)

const (
	bfdSingleHopPort = 3784
	bfdMultihopPort  = 4784
)

// Peer defines a BGP Peer
type BGPPeer struct {
	Address      string `yaml:"address"`
	Port         uint16 `yaml:"port"`
	Interface    string `yaml:"interface"`
	AS           uint32 `yaml:"as"`
	Password     string `yaml:"password"`
	MultiHop     bool   `yaml:"multiHop"`
	MpbgpNexthop string `yaml:"mpbgpNexthop"`
	MpbgpIPv4    string `yaml:"mpbgpIPv4"`
	MpbgpIPv6    string `yaml:"mpbgpIPv6"`

	// BFD Configuration
	BFDEnabled          bool   `yaml:"bfdEnabled"`
	BFDReceiveInterval  uint32 `yaml:"bfdReceiveInterval"`
	BFDTransmitInterval uint32 `yaml:"bfdTransmitInterval"`
	BFDDetectMultiplier uint32 `yaml:"bfdDetectMultiplier"`
	BFDMultihop         bool   `yaml:"bfdMultihop"`
	BFDPort             uint16 `yaml:"bfdPort"`
}

// Config defines the BGP server configuration
type BGPConfig struct {
	AS           uint32 `yaml:"as"`
	RouterID     string `yaml:"routerID"`
	SourceIP     string `yaml:"sourceIP"`
	SourceIF     string `yaml:"sourceIF"`
	MpbgpNexthop string `yaml:"mpbgpNexthop"`
	MpbgpIPv4    string `yaml:"mpbgpIPv4"`
	MpbgpIPv6    string `yaml:"mpbgpIPv6"`

	HoldTime          uint64 `yaml:"holdTime"`
	KeepaliveInterval uint64 `yaml:"keepaliveInterval"`

	// Communities are BGP communities (RFC 1997) attached to every advertised route
	Communities []string `yaml:"communities"`
	// LargeCommunities are BGP large communities (RFC 8092) attached to every advertised route
	LargeCommunities []string `yaml:"largeCommunities"`

	Peers []BGPPeer `yaml:"peers"`

	Zebra ZebraConfig `yaml:"zebra"`

	BMP BMPConfig `yaml:"bmp"`
}

// Defines Zebra connection configuration. More on the topic - https://github.com/osrg/gobgp/blob/master/docs/sources/zebra.md#configuration
type ZebraConfig struct {
	Enabled      bool   `yaml:"enabled"`
	URL          string `yaml:"url"`
	Version      uint32 `yaml:"version"`
	SoftwareName string `yaml:"softwareName"`
}

// BMPConfig defines the BGP Monitoring Protocol (RFC 7854) stations that the
// BGP server reports its peers and routes to.
type BMPConfig struct {
	// Servers are the BMP stations, each written as <IPv4 address>[:<port>] or
	// [<IPv6 address>][:<port>]. The port defaults to 11019.
	Servers []string `yaml:"servers"`
	// Policy selects the routes reported in Route Monitoring messages, one of
	// pre-policy, post-policy, local-rib or all. Defaults to local-rib.
	Policy string `yaml:"policy"`
	// StatisticsTimeout is the interval in seconds between Statistics Reports,
	// 0 disables them. Other values must be between 15 and 65535.
	StatisticsTimeout uint16 `yaml:"statisticsTimeout"`
}

const (
	// BMPPolicyPrePolicy reports the routes received from each peer before import policy is applied
	BMPPolicyPrePolicy = "pre-policy"
	// BMPPolicyPostPolicy reports the routes received from each peer after import policy is applied
	BMPPolicyPostPolicy = "post-policy"
	// BMPPolicyLocalRIB reports the best routes in the local RIB, including the VIP routes kube-vip advertises
	BMPPolicyLocalRIB = "local-rib"
	// BMPPolicyAll reports pre-policy, post-policy and local-rib routes
	BMPPolicyAll = "all"

	// bmpMinStatisticsTimeout is the shortest Statistics Report interval GoBGP accepts
	bmpMinStatisticsTimeout = 15
)

var bmpPolicies = map[string]api.AddBmpRequest_MonitoringPolicy{
	BMPPolicyPrePolicy:  api.AddBmpRequest_MONITORING_POLICY_PRE,
	BMPPolicyPostPolicy: api.AddBmpRequest_MONITORING_POLICY_POST,
	BMPPolicyLocalRIB:   api.AddBmpRequest_MONITORING_POLICY_LOCAL,
	BMPPolicyAll:        api.AddBmpRequest_MONITORING_POLICY_ALL,
}

// ParseBMPServers converts BMP stations written as <IPv4 address>[:<port>] or
// [<IPv6 address>][:<port>] into their addresses, using port 11019 when none
// is given. Surrounding whitespace is ignored and duplicates are rejected.
func ParseBMPServers(servers []string) ([]netip.AddrPort, error) {
	addresses := make([]netip.AddrPort, 0, len(servers))
	for _, server := range servers {
		address, err := parseBMPServer(strings.TrimSpace(server))
		if err != nil {
			return nil, err
		}
		for _, existing := range addresses {
			if existing == address {
				return nil, fmt.Errorf("BMP server %s is configured more than once", address)
			}
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}

func parseBMPServer(server string) (netip.AddrPort, error) {
	if address, err := netip.ParseAddrPort(server); err == nil {
		if address.Port() == 0 {
			return netip.AddrPort{}, fmt.Errorf("BMP server %q is invalid, the port must be between 1 and 65535", server)
		}
		return address, nil
	}

	host := server
	bracketed := strings.HasPrefix(server, "[") && strings.HasSuffix(server, "]")
	if bracketed {
		host = server[1 : len(server)-1]
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("BMP server %q is invalid, expected <IPv4 address>[:<port>] or [<IPv6 address>][:<port>]", server)
	}
	if address.Is6() != bracketed {
		return netip.AddrPort{}, fmt.Errorf("BMP server %q is invalid, IPv6 addresses must be enclosed in square brackets and IPv4 addresses must not", server)
	}
	return netip.AddrPortFrom(address, bmp.BMP_DEFAULT_PORT), nil
}

// ParseBMPPolicy converts a BMP route monitoring policy name into its GoBGP
// value. An empty policy selects local-rib.
func ParseBMPPolicy(policy string) (api.AddBmpRequest_MonitoringPolicy, error) {
	if policy == "" {
		policy = BMPPolicyLocalRIB
	}
	value, ok := bmpPolicies[strings.ToLower(strings.TrimSpace(policy))]
	if !ok {
		return 0, fmt.Errorf("BMP route monitoring policy %q is invalid, expected one of %s, %s, %s or %s",
			policy, BMPPolicyPrePolicy, BMPPolicyPostPolicy, BMPPolicyLocalRIB, BMPPolicyAll)
	}
	return value, nil
}

// Parse validates the BMP settings and returns the stations and the route
// monitoring policy to configure the BGP server with.
func (c BMPConfig) Parse() ([]netip.AddrPort, api.AddBmpRequest_MonitoringPolicy, error) {
	servers, err := ParseBMPServers(c.Servers)
	if err != nil {
		return nil, 0, err
	}
	policy, err := ParseBMPPolicy(c.Policy)
	if err != nil {
		return nil, 0, err
	}
	if c.StatisticsTimeout != 0 && c.StatisticsTimeout < bmpMinStatisticsTimeout {
		return nil, 0, fmt.Errorf("BMP statistics timeout %d is invalid, it must be 0 to disable Statistics Reports or between %d and 65535 seconds",
			c.StatisticsTimeout, bmpMinStatisticsTimeout)
	}
	return servers, policy, nil
}

// ParseBGPCommunities converts BGP communities (RFC 1997) into their 32-bit
// values. Each community is either <0-65535>:<0-65535> (e.g. 65000:100) or a
// well-known community name (e.g. no-export). Surrounding whitespace is ignored.
func ParseBGPCommunities(communities []string) ([]uint32, error) {
	values := make([]uint32, 0, len(communities))
	for _, community := range communities {
		value, err := parseBGPCommunity(strings.TrimSpace(community))
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}

func parseBGPCommunity(community string) (uint32, error) {
	if wellKnown, ok := bgp.WellKnownCommunityValueMap[strings.ToLower(community)]; ok {
		return uint32(wellKnown), nil
	}

	high, low, found := strings.Cut(community, ":")
	if !found {
		return 0, fmt.Errorf("BGP community %q is invalid, expected <0-65535>:<0-65535> or a well-known community name", community)
	}
	asn, err := strconv.ParseUint(high, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("BGP community %q is invalid, %q is not a number between 0 and 65535", community, high)
	}
	value, err := strconv.ParseUint(low, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("BGP community %q is invalid, %q is not a number between 0 and 65535", community, low)
	}
	return uint32(asn)<<16 | uint32(value), nil
}

// ParseBGPLargeCommunities converts BGP large communities (RFC 8092) written as
// <0-4294967295>:<0-4294967295>:<0-4294967295> (e.g. 4200000000:1:2).
// Surrounding whitespace is ignored.
func ParseBGPLargeCommunities(communities []string) ([]*bgp.LargeCommunity, error) {
	values := make([]*bgp.LargeCommunity, 0, len(communities))
	for _, community := range communities {
		community = strings.TrimSpace(community)
		value, err := bgp.ParseLargeCommunity(community)
		if err != nil {
			return nil, fmt.Errorf("BGP large community %q is invalid, expected <0-4294967295>:<0-4294967295>:<0-4294967295>", community)
		}
		values = append(values, value)
	}
	return values, nil
}

// BGP Peer layout is as follows:
// <address>:<AS>:<password>:<multihop>:<port>:<optional mpbgp options>:<BFD options>

// <address> - IP address of the peer. For IPv6 addresses, the address should be enclosed in square brackets (e.g. [fd00:100:64::2]). For unnumbered peers, the address should be prefixed with "unnumbered:" followed by the interface name (e.g. unnumbered:eth0).
// <AS> - Autonomous System number of the peer (e.g. 65000)
// <password> - Optional password for BGP authentication (e.g. secret)
// <multihop> - Optional flag to indicate if this is a multihop peer (true/false, default: false)
// <port> - Optional BGP port number (default: 179)
// <optional mpbgp options> - Optional MP-BGP parameters in the format of key=value pairs separated by ';' (e.g. mpbgp_nexthop=auto_sourceif;mpbgp_ipv4=). An IPv6 address has to be enclosed in square brackets, like the address of the peer (e.g. mpbgp_nexthop=fixed;mpbgp_ipv6=[fd00:100:64::10])
// <BFD options> - Optional BFD parameters (if any) in the format of semicolon-separated values (enable, receive_interval, transmit_interval, detect_multiplier, optional multihop, optional destination port) (e.g. true;300;300;3 or true;300;300;3;true;4784)
// BFD multihop defaults to the <multihop> setting of the peer.
// The BFD destination port defaults to 3784 for single-hop and 4784 for multihop sessions.

// ParseBGPPeerConfig - take a string and parses it into an array of peers
func ParseBGPPeerConfig(config string) (bgpPeers []BGPPeer, err error) {
	peers := strings.Split(config, ",")
	if len(peers) == 0 || config == "" {
		return nil, fmt.Errorf("no BGP Peer configurations found")
	}

	for x := range peers {
		peerStr := peers[x]
		if peerStr == "" {
			continue
		}

		// Look at address peer
		isV6Peer := peerStr[0] == '['
		isUnnumberedPeer := strings.HasPrefix(peerStr, "unnumbered:")

		address := ""
		if isV6Peer {
			addressEndPos := strings.IndexByte(peerStr, ']')
			if addressEndPos == -1 {
				return nil, fmt.Errorf("no matching ] found for IPv6 BGP Peer")
			}
			address = peerStr[1:addressEndPos]
			peerStr = peerStr[addressEndPos+1:]
		} else if isUnnumberedPeer {
			unnumberedEndPos := strings.IndexByte(peerStr, ':')
			peerStr = peerStr[unnumberedEndPos+1:]
		}

		// The first five fields never hold a colon. The MP-BGP and BFD options that follow
		// them can hold an IPv6 address in square brackets, which must not be split.
		peer := strings.SplitN(peerStr, ":", 6)
		if len(peer) == 6 {
			peer = append(peer[:5], splitBGPPeerOptions(peer[5])...)
		}
		// More fields than <BFD options> means an option held a colon outside of square
		// brackets, such as an IPv6 address written without them. Its value would be cut short.
		if len(peer) > 7 {
			return nil, fmt.Errorf("BGP Peer has too many fields [%s]", strings.Join(peer[5:], ":"))
		}
		if len(peer) < 2 && !isUnnumberedPeer {
			return nil, fmt.Errorf("mandatory peering params <host>:<AS> incomplete")
		}

		iface := ""
		if isUnnumberedPeer {
			iface = peer[0]
		} else if !isV6Peer {
			address = peer[0]
		}

		// Look at peer[1] for AS number
		var ASNumber uint64
		if len(peer) >= 2 {
			ASNumber, err = strconv.ParseUint(peer[1], 10, 32)
			if err != nil {
				return nil, fmt.Errorf("BGP Peer AS format error [%s]", peer[1])
			}
		}

		// Look at peer[2] for password
		password := ""
		if len(peer) >= 3 {
			password = peer[2]
		}

		// Look at peer[3] for multihop
		multiHop := false
		if len(peer) >= 4 && peer[3] != "" {
			multiHop, err = strconv.ParseBool(peer[3])
			if err != nil {
				return nil, fmt.Errorf("BGP MultiHop format error (true/false) [%s]", peer[3])
			}
		}

		// Look at peer[4] for BGP port
		var port uint64
		if len(peer) >= 5 {
			if peer[4] == "" {
				port = 179
			} else {
				port, err = strconv.ParseUint(peer[4], 10, 16)
				if err != nil {
					return nil, fmt.Errorf("BGP Peer Port format error [%s]", peer[4])
				}
			}
		} else if !isUnnumberedPeer {
			port = 179
		}

		// Look at peer[5] for optional MP-BGP parameters
		var mpbgpNexthop, mpbgpIPv4, mpbgpIPv6 string

		if len(peer) >= 6 && peer[5] != "" {
			configData := strings.Split(peer[5], ";")
			for _, cfg := range configData {
				c := strings.Split(cfg, "=")
				if len(c) < 2 {
					return nil, fmt.Errorf("peer configuration parameter '%s' is missing a value (expected key=value)", c[0])
				}
				switch c[0] {
				case "mpbgp_nexthop":
					mpbgpNexthop = c[1]
				case "mpbgp_ipv4":
					mpbgpIPv4 = c[1]
				case "mpbgp_ipv6":
					mpbgpIPv6 = c[1]
					// The address holds the separator of the fields, so it has to be enclosed
					// in square brackets, like the address of the peer
					if mpbgpIPv6 != "" {
						if !strings.HasPrefix(mpbgpIPv6, "[") {
							return nil, fmt.Errorf("mpbgp_ipv6 address must be enclosed in square brackets (e.g. mpbgp_ipv6=[fd00::1]) [%s]", strings.Join(peer[5:], ":"))
						}
						mpbgpIPv6, err = trimIPv6Brackets(mpbgpIPv6)
						if err != nil {
							return nil, fmt.Errorf("mpbgp_ipv6: %w [%s]", err, strings.Join(peer[5:], ":"))
						}
					}
				default:
					return nil, fmt.Errorf("peer configuration parameter '%s' is not supported", c[0])
				}
			}

		}

		// Look at peer[6] for optional BFD parameters (if any)
		bfdEnabled := false
		bfdReceiveInterval := uint64(300)
		bfdTransmitInterval := uint64(300)
		bfdDetectMultiplier := uint64(3)
		bfdMultihop := false
		bfdMultihopSet := false
		bfdPort := uint64(0)

		if len(peer) >= 7 && peer[6] != "" {
			c := strings.Split(peer[6], ";")
			if len(c) < 4 {
				return nil, fmt.Errorf("BFD configuration error: at least 4 parameters are required (enable, receive_interval, transmit_interval, detect_multiplier) [%s]", peer[6])
			}
			bfdEnabled, err = strconv.ParseBool(c[0])
			if err != nil {
				return nil, fmt.Errorf("BFD configuration error: invalid value for bfd_enabled (true/false) [%s]", c[0])
			}

			if c[1] != "" {
				bfdReceiveInterval, err = strconv.ParseUint(c[1], 10, 32)
				if err != nil {
					return nil, fmt.Errorf("BFD configuration error: invalid value for bfd_receive_interval [%s]", c[1])
				}
			}

			if c[2] != "" {
				bfdTransmitInterval, err = strconv.ParseUint(c[2], 10, 32)
				if err != nil {
					return nil, fmt.Errorf("BFD configuration error: invalid value for bfd_transmit_interval [%s]", c[2])
				}
			}
			if c[3] != "" {
				bfdDetectMultiplier, err = strconv.ParseUint(c[3], 10, 32)
				if err != nil {
					return nil, fmt.Errorf("BFD configuration error: invalid value for bfd_detect_multiplier [%s]", c[3])
				}
			}
			if len(c) > 4 && c[4] != "" {
				bfdMultihop, err = strconv.ParseBool(c[4])
				if err != nil {
					return nil, fmt.Errorf("BFD configuration error: invalid value for bfd_multihop (true/false) [%s]", c[4])
				}
				bfdMultihopSet = true
			}
			if len(c) > 5 && c[5] != "" {
				bfdPort, err = strconv.ParseUint(c[5], 10, 16)
				if err != nil || bfdPort == 0 {
					return nil, fmt.Errorf("BFD configuration error: invalid value for bfd_port [%s]", c[5])
				}
			}
		}

		peerConfig := BGPPeer{
			Address: address,
			//nolint:gosec // previously parsed into uint32
			AS:                  uint32(ASNumber),
			Port:                uint16(port),
			Interface:           iface,
			Password:            password,
			MultiHop:            multiHop,
			MpbgpNexthop:        mpbgpNexthop,
			MpbgpIPv4:           mpbgpIPv4,
			MpbgpIPv6:           mpbgpIPv6,
			BFDEnabled:          bfdEnabled,
			BFDReceiveInterval:  uint32(bfdReceiveInterval),
			BFDTransmitInterval: uint32(bfdTransmitInterval),
			BFDDetectMultiplier: uint32(bfdDetectMultiplier),
			BFDMultihop:         bfdMultihop,
			BFDPort:             uint16(bfdPort),
		}
		peerConfig.setBFDDefaults(bfdMultihopSet)

		bgpPeers = append(bgpPeers, peerConfig)
	}
	return
}

// setBFDDefaults sets the BFD multihop flag to the multihop setting of the peer, unless
// it was set, and the BFD destination port to the port of RFC 5881 or RFC 5883.
func (p *BGPPeer) setBFDDefaults(multihopSet bool) {
	if !p.BFDEnabled {
		return
	}
	if !multihopSet {
		p.BFDMultihop = p.MultiHop
	}
	if p.BFDPort == 0 {
		p.BFDPort = bfdSingleHopPort
		if p.BFDMultihop {
			p.BFDPort = bfdMultihopPort
		}
	}
}

// setBFDFileDefaults sets the BFD defaults of the peers in a configuration file.
func setBFDFileDefaults(config *Config, data []byte) error {
	type bfdFields struct {
		BFDMultihop *bool `yaml:"bfdMultihop"`
	}
	var file struct {
		BGPConfig struct {
			Peers []bfdFields `yaml:"peers"`
		} `yaml:"bgpConfig"`
		BGPPeerConfig *bfdFields `yaml:"bgpPeerConfig"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return err
	}
	for i, peer := range file.BGPConfig.Peers {
		config.BGPConfig.Peers[i].setBFDDefaults(peer.BFDMultihop != nil)
	}
	if file.BGPPeerConfig != nil {
		config.BGPPeerConfig.setBFDDefaults(file.BGPPeerConfig.BFDMultihop != nil)
	}
	return nil
}

// trimIPv6Brackets removes the square brackets around an IPv6 address (e.g. [fd00::1]).
// A value without any square bracket is returned as it is. Empty brackets, or square
// brackets anywhere else or only one of them, are an error.
func trimIPv6Brackets(value string) (string, error) {
	if !strings.ContainsAny(value, "[]") {
		return value, nil
	}
	inner, ok := strings.CutPrefix(value, "[")
	if ok {
		inner, ok = strings.CutSuffix(inner, "]")
	}
	if !ok || strings.ContainsAny(inner, "[]") {
		return "", fmt.Errorf("IPv6 address must be enclosed in exactly one pair of square brackets (e.g. [fd00::1]) [%s]", value)
	}
	if inner == "" {
		return "", fmt.Errorf("IPv6 address in square brackets is empty [%s]", value)
	}
	return inner, nil
}

// trimMpbgpIPv6Brackets removes the square brackets around the MP-BGP IPv6 addresses of
// a configuration (global, bgpPeerConfig and every peer), so that they are written the same
// way as in bgp_peers and in the mpbgp_ipv6 environment variable.
func trimMpbgpIPv6Brackets(config *Config) error {
	addresses := []*string{&config.BGPConfig.MpbgpIPv6, &config.BGPPeerConfig.MpbgpIPv6}
	for i := range config.BGPConfig.Peers {
		addresses = append(addresses, &config.BGPConfig.Peers[i].MpbgpIPv6)
	}
	for _, address := range addresses {
		trimmed, err := trimIPv6Brackets(*address)
		if err != nil {
			return fmt.Errorf("mpbgpIPv6: %w", err)
		}
		*address = trimmed
	}
	return nil
}

// splitBGPPeerOptions splits the MP-BGP and BFD options of a peer at the colons.
// A colon inside square brackets is not a separator, so that an option can
// hold an IPv6 address (e.g. mpbgp_ipv6=[fd00::1]).
func splitBGPPeerOptions(options string) []string {
	var fields []string

	start := 0
	inBrackets := false
	for i := 0; i < len(options); i++ {
		switch options[i] {
		case '[':
			// A bracket that is never closed doesn't enclose anything
			inBrackets = strings.IndexByte(options[i:], ']') != -1
		case ']':
			inBrackets = false
		case ':':
			if !inBrackets {
				fields = append(fields, options[start:i])
				start = i + 1
			}
		}
	}

	return append(fields, options[start:])
}

func (p *BGPPeer) FindMpbgpAddresses(ap *api.Peer, server *BGPConfig) (string, string, error) {
	var ipv4Address, ipv6Address string

	mode := server.MpbgpNexthop
	if p.MpbgpNexthop != "" {
		mode = p.MpbgpNexthop
	}

	switch mode {
	case "fixed":
		ap.Transport.LocalAddress = server.SourceIP

		ipv4 := server.MpbgpIPv4
		if p.MpbgpIPv4 != "" {
			ipv4 = p.MpbgpIPv4
		}

		ipv6 := server.MpbgpIPv6
		if p.MpbgpIPv6 != "" {
			ipv6 = p.MpbgpIPv6
		}

		if ipv4 == "" && ipv6 == "" {
			return "", "", fmt.Errorf("to use MP-BGP with fixed address at least one IPv4 or IPv6 address has to be provided [current - IPv4: %s, IPv6: %s]",
				ipv4, ipv6)
		}

		if ipv4 != "" {
			if !utils.IsIPv4(ipv4) {
				return "", "", fmt.Errorf("provided address '%s' is not a valid IPv4 address", ipv4)
			}
		}
		if ipv6 != "" {
			if !utils.IsIPv6(ipv6) {
				return "", "", fmt.Errorf("provided address '%s' is not a valid IPv6 address", ipv6)
			}
		}

		ipv4Address = ipv4
		ipv6Address = ipv6
	case "auto_sourceip":
		ap.Transport.LocalAddress = server.SourceIP

		// Resolve the local interface by SourceIP
		iface, err := utils.GetInterfaceByIP(server.SourceIP)
		if err != nil {
			return "", "", fmt.Errorf("failed to get interface by IP: %v", err)
		}

		if utils.IsIPv4(server.SourceIP) {
			// Get the non link-local IPv6 address on that interface
			ipv6Address, err = utils.GetNonLinkLocalIP(iface, netlink.FAMILY_V6)
			if err != nil {
				return "", "", fmt.Errorf("failed to get non link-local IPv6 address: %v", err)
			}
		} else {
			// Get the non link-local IPv4 address on that interface
			ipv4Address, err = utils.GetNonLinkLocalIP(iface, netlink.FAMILY_V4)
			if err != nil {
				return "", "", fmt.Errorf("failed to get non link-local IPv4 address: %v", err)
			}
		}
	case "auto_sourceif":
		ap.Transport.BindInterface = server.SourceIF

		iface, err := netlink.LinkByName(server.SourceIF)
		if err != nil {
			return "", "", fmt.Errorf("failed to get interface by name: %v", err)
		}

		// Get the non link-local IPv4 address on that interface
		ipv4Address, err = utils.GetNonLinkLocalIP(&iface, netlink.FAMILY_V4)
		if err != nil {
			return "", "", fmt.Errorf("failed to get non link-local IPv4 address: %v", err)
		}

		// Get the non link-local IPv6 address on that interface
		ipv6Address, err = utils.GetNonLinkLocalIP(&iface, netlink.FAMILY_V6)
		if err != nil {
			return "", "", fmt.Errorf("failed to get non link-local IPv6 address: %v", err)
		}
	default:
		return "", "", fmt.Errorf("option %q for MP-BPG nexthop is not supported", mode)
	}

	return ipv4Address, ipv6Address, nil
}

func (p *BGPPeer) SetMpbgpOptions(server *BGPConfig) {
	if p.MpbgpNexthop == "" {
		p.MpbgpNexthop = server.MpbgpNexthop
	}

	if p.MpbgpIPv4 == "" {
		p.MpbgpIPv4 = server.MpbgpIPv4
	}

	if p.MpbgpIPv6 == "" {
		p.MpbgpIPv6 = server.MpbgpIPv6
	}
}
