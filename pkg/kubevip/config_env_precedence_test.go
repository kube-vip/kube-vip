package kubevip

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestParseEnvironmentPreservesConfiguredARPAndDHCPValues(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		set  func(*Config) string
		want string
	}{
		{
			name: "ARP broadcast rate",
			cfg:  Config{ArpBroadcastRate: 1234},
			set: func(c *Config) string {
				return strconv.FormatInt(c.ArpBroadcastRate, 10)
			},
			want: "1234",
		},
		{
			name: "DHCP mode",
			cfg:  Config{DNSMode: "first", DHCPMode: "ipv6"},
			set: func(c *Config) string {
				return c.DHCPMode
			},
			want: "ipv6",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetEnv(t, vipArpRate)
			unsetEnv(t, dhcpMode)
			unsetEnv(t, dnsMode)

			config := tt.cfg
			if err := ParseEnvironment(&config); err != nil {
				t.Fatalf("ParseEnvironment() error = %v", err)
			}

			if got := tt.set(&config); got != tt.want {
				t.Fatalf("configured value was overwritten: got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseEnvironmentDefaultsARPAndDHCPValues(t *testing.T) {
	unsetEnv(t, vipArpRate)
	unsetEnv(t, dhcpMode)
	unsetEnv(t, dnsMode)

	config := Config{DNSMode: "first"}
	if err := ParseEnvironment(&config); err != nil {
		t.Fatalf("ParseEnvironment() error = %v", err)
	}

	if config.ArpBroadcastRate != 3000 {
		t.Fatalf("ArpBroadcastRate = %d, want 3000", config.ArpBroadcastRate)
	}
	if config.DHCPMode != "ipv4" {
		t.Fatalf("DHCPMode = %q, want %q", config.DHCPMode, "ipv4")
	}
}

func TestParseEnvironmentOverridesConfiguredARPAndDHCPValues(t *testing.T) {
	t.Setenv(vipArpRate, "5678")
	t.Setenv(dhcpMode, "dual")

	config := Config{ArpBroadcastRate: 1234, DHCPMode: "ipv6"}
	if err := ParseEnvironment(&config); err != nil {
		t.Fatalf("ParseEnvironment() error = %v", err)
	}

	if config.ArpBroadcastRate != 5678 {
		t.Fatalf("ArpBroadcastRate = %d, want 5678", config.ArpBroadcastRate)
	}
	if config.DHCPMode != "dual" {
		t.Fatalf("DHCPMode = %q, want %q", config.DHCPMode, "dual")
	}
}

func TestParseEnvironmentPreservesConfigFileARPRate(t *testing.T) {
	unsetEnv(t, vipArpRate)

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("arpBroadcastRate: 1234\n"), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	config := Config{}
	if err := MergeConfigFromFile(&config, path); err != nil {
		t.Fatalf("MergeConfigFromFile() error = %v", err)
	}
	if err := ParseEnvironment(&config); err != nil {
		t.Fatalf("ParseEnvironment() error = %v", err)
	}

	if config.ArpBroadcastRate != 1234 {
		t.Fatalf("ArpBroadcastRate = %d, want 1234", config.ArpBroadcastRate)
	}
}

func TestLoadConfigFromFileDHCPAndDNSModes(t *testing.T) {
	tests := []struct {
		name    string
		ext     string
		content string
	}{
		{
			name:    "YAML",
			ext:     ".yaml",
			content: "dnsDualStackMode: dual\ndhcpDualStackMode: ipv6\n",
		},
		{
			name:    "JSON",
			ext:     ".json",
			content: `{"dnsDualStackMode":"dual","dhcpDualStackMode":"ipv6"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetEnv(t, dhcpMode)
			unsetEnv(t, dnsMode)

			path := filepath.Join(t.TempDir(), "config"+tt.ext)
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatalf("write config file: %v", err)
			}

			config, err := LoadConfigFromFile(path)
			if err != nil {
				t.Fatalf("LoadConfigFromFile() error = %v", err)
			}
			if err := ParseEnvironment(config); err != nil {
				t.Fatalf("ParseEnvironment() error = %v", err)
			}
			if config.DNSMode != "dual" {
				t.Fatalf("DNSMode = %q, want %q", config.DNSMode, "dual")
			}
			if config.DHCPMode != "ipv6" {
				t.Fatalf("DHCPMode = %q, want %q", config.DHCPMode, "ipv6")
			}
		})
	}
}

func TestParseEnvironmentBGPRouterIDFromInterface(t *testing.T) {
	stubFindIPAddress(t, map[string]string{"eth1": "203.0.113.1"})
	empty, routerID := "", "192.0.2.1"

	tests := []struct {
		name       string
		iface      string
		routerID   *string
		configured string
		want       string
		wantErr    bool
	}{
		{name: "bgp_routerid unset", iface: "eth1", want: "203.0.113.1"},
		{name: "bgp_routerid unset with a configured router ID", iface: "eth1", configured: "198.51.100.1", want: "198.51.100.1"},
		// Generated manifests carry bgp_routerid without a value unless --bgpRouterID is given.
		{name: "bgp_routerid empty", iface: "eth1", routerID: &empty, configured: "198.51.100.1", want: "203.0.113.1"},
		{name: "bgp_routerid set", iface: "eth1", routerID: &routerID, want: routerID},
		{name: "bgp_routerid set with an unknown interface", iface: "eth9", routerID: &routerID, want: routerID},
		{name: "bgp_routerid unset with an unknown interface", iface: "eth9", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(bgpRouterInterface, tt.iface)
			if tt.routerID != nil {
				t.Setenv(bgpRouterID, *tt.routerID)
			} else {
				unsetEnv(t, bgpRouterID)
			}

			config := Config{BGPConfig: BGPConfig{RouterID: tt.configured}}
			err := ParseEnvironment(&config)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseEnvironment() error = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseEnvironment() error = %v", err)
			}
			if config.BGPConfig.RouterID != tt.want {
				t.Fatalf("RouterID = %q, want %q", config.BGPConfig.RouterID, tt.want)
			}
		})
	}
}

func TestParseEnvironmentEmptyBGPRouterIDClearsConfiguredValue(t *testing.T) {
	unsetEnv(t, bgpRouterInterface)
	t.Setenv(bgpRouterID, "")

	config := Config{BGPConfig: BGPConfig{RouterID: "198.51.100.1"}}
	if err := ParseEnvironment(&config); err != nil {
		t.Fatalf("ParseEnvironment() error = %v", err)
	}
	if config.BGPConfig.RouterID != "" {
		t.Fatalf("RouterID = %q, want it cleared", config.BGPConfig.RouterID)
	}
}

// stubFindIPAddress makes the bgp_routerinterface lookup return the given addresses, keyed by interface name.
func stubFindIPAddress(t *testing.T, addresses map[string]string) {
	t.Helper()
	original := findIPAddress
	t.Cleanup(func() { findIPAddress = original })
	findIPAddress = func(name string) (string, string, error) {
		address, ok := addresses[name]
		if !ok {
			return "", "", fmt.Errorf("unknown interface [%s]", name)
		}
		return name, address, nil
	}
}

func unsetEnv(t *testing.T, name string) {
	t.Helper()
	value, present := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(name, value)
		} else {
			_ = os.Unsetenv(name)
		}
	})
}

func TestMergeConfigFromFileMpbgpIPv6(t *testing.T) {
	cases := []struct {
		name     string
		file     string
		wantIPv6 string
		wantPeer string
		wantErr  bool
	}{
		{
			name:     "without square brackets",
			file:     "bgpConfig:\n  mpbgpIPv6: \"fd00::1\"\n  peers:\n    - address: 192.168.0.10\n      mpbgpIPv6: \"fd00::2\"\n",
			wantIPv6: "fd00::1",
			wantPeer: "fd00::2",
		},
		{
			name:     "in square brackets",
			file:     "bgpConfig:\n  mpbgpIPv6: \"[fd00::1]\"\n  peers:\n    - address: 192.168.0.10\n      mpbgpIPv6: \"[fd00::2]\"\n",
			wantIPv6: "fd00::1",
			wantPeer: "fd00::2",
		},
		{
			name:    "empty square brackets",
			file:    "bgpConfig:\n  mpbgpIPv6: \"[]\"\n",
			wantErr: true,
		},
		{
			name:    "unbalanced square brackets on a peer",
			file:    "bgpConfig:\n  peers:\n    - address: 192.168.0.10\n      mpbgpIPv6: \"[fd00::2\"\n",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
				t.Fatalf("write config file: %v", err)
			}

			config := Config{}
			err := MergeConfigFromFile(&config, path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got MpbgpIPv6 = %q", config.BGPConfig.MpbgpIPv6)
				}
				return
			}
			if err != nil {
				t.Fatalf("MergeConfigFromFile() error = %v", err)
			}
			if config.BGPConfig.MpbgpIPv6 != tc.wantIPv6 {
				t.Fatalf("MpbgpIPv6 = %q, want %q", config.BGPConfig.MpbgpIPv6, tc.wantIPv6)
			}
			if got := config.BGPConfig.Peers[0].MpbgpIPv6; got != tc.wantPeer {
				t.Fatalf("Peers[0].MpbgpIPv6 = %q, want %q", got, tc.wantPeer)
			}
		})
	}
}
