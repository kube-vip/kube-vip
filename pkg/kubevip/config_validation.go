package kubevip

import (
	"fmt"
	"math"
	"net/url"
	"strings"

	"github.com/kube-vip/kube-vip/pkg/utils"
)

const (
	// nftables object names are limited to 255 bytes. Reserve space for the
	// prefix and address-family suffix added to the instance name.
	nftablesNameMaxLength     = 255
	egressNftablesTablePrefix = "kube_vip_"
	egressNftablesTableSuffix = "_v4"
	instanceNameMaxLength     = nftablesNameMaxLength - len(egressNftablesTablePrefix) - len(egressNftablesTableSuffix)
)

// Validate runs configuration checks that are independent of host state.
// This should be called after all config sources (flags, file, env vars) are merged.
func (c *Config) Validate() error {
	if c.LogFormat != "" && c.LogFormat != "text" && c.LogFormat != "json" {
		return fmt.Errorf("logFormat %q is invalid, expected text or json", c.LogFormat)
	}
	if c.LogTimestampFormat != "" && c.LogTimestampFormat != "rfc3339" && c.LogTimestampFormat != "unix-ms" {
		return fmt.Errorf("logTimestampFormat %q is invalid, expected rfc3339 or unix-ms", c.LogTimestampFormat)
	}
	if err := validateHealthCheckAddress(c.ControlPlaneHealthCheck.Address); err != nil {
		return err
	}
	if err := validateHealthCheckClientCertificate(c.ControlPlaneHealthCheck); err != nil {
		return err
	}
	if err := c.validateHealthCheckGateVIP(); err != nil {
		return err
	}
	if err := validateInstanceName(c.InstanceName); err != nil {
		return err
	}
	if err := validateRoutingProtocol(c.RoutingProtocol); err != nil {
		return err
	}
	if err := validatePprof(c.EnablePprof, c.PprofHTTPServer); err != nil {
		return err
	}
	if _, _, err := c.BGPConfig.BMP.Parse(); err != nil {
		return err
	}
	if err := validateBGPCommunities(c.BGPConfig); err != nil {
		return err
	}

	return nil
}

// validateBGPCommunities rejects communities that cannot be attached to
// advertised routes, so a typo is reported before any manifest is generated or
// the manager connects to the cluster.
func validateBGPCommunities(c BGPConfig) error {
	if _, err := ParseBGPCommunities(c.Communities); err != nil {
		return err
	}
	if _, err := ParseBGPLargeCommunities(c.LargeCommunities); err != nil {
		return err
	}
	return nil
}

// validatePprof rejects profiling being enabled with nowhere to serve it.
func validatePprof(enabled bool, addr string) error {
	if enabled && addr == "" {
		return fmt.Errorf("pprof is enabled but no pprof server address is set")
	}
	return nil
}

// validateRoutingProtocol rejects values the kernel cannot represent: netlink
// carries the address and route protocol in a single byte, so a larger value is
// silently truncated on the wire and never matches on readback.
func validateRoutingProtocol(protocol int) error {
	if protocol < 0 || protocol > math.MaxUint8 {
		return fmt.Errorf("routingProtocol %d is out of range, must be between 0 and %d", protocol, math.MaxUint8)
	}
	return nil
}

func validateHealthCheckClientCertificate(healthCheck HealthCheck) error {
	if (healthCheck.ClientCertPath == "") != (healthCheck.ClientKeyPath == "") {
		return fmt.Errorf("control-plane health check client certificate and key paths must be configured together")
	}
	return nil
}

func validateInstanceName(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > instanceNameMaxLength {
		return fmt.Errorf("instance_name is %d bytes, must not exceed %d bytes so the %q prefix and %q or %q suffix fit within the nftables %d-byte name limit",
			len(name), instanceNameMaxLength, egressNftablesTablePrefix, "_v4", "_v6", nftablesNameMaxLength)
	}

	for position, char := range name {
		if isValidNftablesNameCharacter(char) {
			continue
		}
		return fmt.Errorf("instance_name %q contains invalid character %q at byte %d; only ASCII letters, digits, '.', '-' and '_' are allowed",
			name, char, position)
	}
	return nil
}

func isValidNftablesNameCharacter(char rune) bool {
	return char >= 'a' && char <= 'z' ||
		char >= 'A' && char <= 'Z' ||
		char >= '0' && char <= '9' ||
		char == '_' || char == '-' || char == '.'
}

func validateHealthCheckAddress(address string) error {
	if address == "" {
		return nil
	}

	parsedURL, err := url.ParseRequestURI(address)
	if err != nil {
		return fmt.Errorf("control_plane_health_check_address %q is not a valid URL: %w", address, err)
	}

	scheme := strings.ToLower(parsedURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("control_plane_health_check_address %q has unsupported scheme %q, expected http or https", address, parsedURL.Scheme)
	}

	return nil
}

func (c *Config) validateHealthCheckGateVIP() error {
	hc := c.ControlPlaneHealthCheck
	if !hc.GateVIP {
		return nil
	}
	// With leader election, the election already decides who holds the VIP.
	if !c.EnableBGP || c.EnableLeaderElection || hc.Address == "" {
		return fmt.Errorf("control_plane_health_check_gate_vip requires bgp_enable and control_plane_health_check_address, without vip_leaderelection")
	}
	// Only IP VIPs are supported. When the VIP is a DNS name, kube-vip resolves it
	// every few seconds and adds the resolved IP to the interface each time (see
	// vip.IPUpdater), regardless of the health check. The health check would remove
	// the VIP and the next resolve would add it back. Supporting DNS names needs
	// that loop to follow the health check too.
	address := c.VIP
	if c.Address != "" {
		address = c.Address
	}
	for _, addr := range strings.Split(address, ",") {
		if addr = strings.TrimSpace(addr); addr != "" && !utils.IsIP(addr) {
			return fmt.Errorf("control_plane_health_check_gate_vip requires the VIP to be an IP address, got %q", addr)
		}
	}
	return nil
}
