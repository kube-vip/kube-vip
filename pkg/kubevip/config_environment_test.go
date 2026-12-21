package kubevip

import (
	"testing"

	"github.com/kube-vip/kube-vip/pkg/metrics"
)

func TestParseEnvironmentSkipDAD(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    bool
		wantErr bool
	}{
		{name: "unset keeps default false", value: "", want: false},
		{name: "true enables", value: "true", want: true},
		{name: "false disables", value: "false", want: false},
		{name: "garbage errors", value: "not-a-bool", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value != "" {
				t.Setenv(vipSkipDAD, tc.value)
			}
			c := &Config{}
			err := ParseEnvironment(c)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.SkipDAD != tc.want {
				t.Fatalf("SkipDAD = %v, want %v", c.SkipDAD, tc.want)
			}
		})
	}
}

func TestParseEnvironmentEnablePprof(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    bool
		wantErr bool
	}{
		{name: "unset keeps default false", value: "", want: false},
		{name: "true enables", value: "true", want: true},
		{name: "false disables", value: "false", want: false},
		{name: "garbage errors", value: "not-a-bool", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value != "" {
				t.Setenv(enablePprof, tc.value)
			}
			c := &Config{}
			err := ParseEnvironment(c)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.EnablePprof != tc.want {
				t.Fatalf("EnablePprof = %v, want %v", c.EnablePprof, tc.want)
			}
		})
	}
}

func TestParseEnvironmentPprofServer(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "unset keeps default value", value: "", want: metrics.DefaultPprofHTTPServer},
		{name: "true configures the value as defined", value: "127.0.0.1:7070", want: "127.0.0.1:7070"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value != "" {
				t.Setenv(pprofServer, tc.value)
			}
			// The flag default is already in the config by the time the
			// environment is parsed, so start from it.
			c := &Config{PprofHTTPServer: metrics.DefaultPprofHTTPServer}
			if err := ParseEnvironment(c); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.PprofHTTPServer != tc.want {
				t.Fatalf("PprofHTTPServer = %q, want %q", c.PprofHTTPServer, tc.want)
			}
		})
	}
}

func TestParseEnvironmentControlPlaneHealthCheckClientCertificate(t *testing.T) {
	t.Setenv(controlPlaneHealthCheckClientCertPath, "/tls/client.crt")
	t.Setenv(controlPlaneHealthCheckClientKeyPath, "/tls/client.key")

	config := &Config{}
	if err := ParseEnvironment(config); err != nil {
		t.Fatalf("ParseEnvironment() error = %v", err)
	}
	if config.ControlPlaneHealthCheck.ClientCertPath != "/tls/client.crt" {
		t.Fatalf("ClientCertPath = %q", config.ControlPlaneHealthCheck.ClientCertPath)
	}
	if config.ControlPlaneHealthCheck.ClientKeyPath != "/tls/client.key" {
		t.Fatalf("ClientKeyPath = %q", config.ControlPlaneHealthCheck.ClientKeyPath)
	}
}

func TestParseEnvironmentMpbgpIPv6(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{name: "without square brackets", value: "fd00::1", want: "fd00::1"},
		{name: "in square brackets", value: "[fd00::1]", want: "fd00::1"},
		{name: "empty", value: "", want: ""},
		{name: "empty square brackets", value: "[]", wantErr: true},
		{name: "unclosed square bracket", value: "[fd00::1", wantErr: true},
		{name: "doubled square brackets", value: "[[fd00::1]]", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(mpbgpIPv6, tc.value)
			// An explicitly set variable replaces a value from the configuration file
			c := &Config{BGPConfig: BGPConfig{MpbgpIPv6: "fd00::99"}}
			err := ParseEnvironment(c)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got MpbgpIPv6 = %q", c.BGPConfig.MpbgpIPv6)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.BGPConfig.MpbgpIPv6 != tc.want {
				t.Fatalf("MpbgpIPv6 = %q, want %q", c.BGPConfig.MpbgpIPv6, tc.want)
			}
		})
	}
}

func TestParseEnvironmentHealthCheckPort(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "port", value: "8080", want: 8080},
		{name: "zero disables the health check", value: "0", want: 0},
		{name: "empty keeps the configured port", value: "", want: 9090},
		{name: "privileged port", value: "80", wantErr: true},
		{name: "negative", value: "-1", wantErr: true},
		{name: "not a number", value: "http", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(healthCheckPort, tc.value)
			// An explicitly set variable replaces a value from the configuration file
			c := &Config{HealthCheckPort: 9090}
			err := ParseEnvironment(c)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got HealthCheckPort = %d", c.HealthCheckPort)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.HealthCheckPort != tc.want {
				t.Fatalf("HealthCheckPort = %d, want %d", c.HealthCheckPort, tc.want)
			}
		})
	}
}
