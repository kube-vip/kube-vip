package vip

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kube-vip/kube-vip/pkg/iptables"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func Test_findRules(t *testing.T) {
	e := Egress{comment: Comment + "-" + "default"}
	type args struct {
		rules []string
	}
	tests := []struct {
		name string
		args args
		want [][]string
	}{
		{
			"test",
			args{[]string{
				"-A PREROUTING -m comment --comment \"cali:6gwbT8clXdHdC1b1\" -j cali-PREROUTING",
				fmt.Sprintf("-A KUBE-VIP-EGRESS -s 172.17.88.190/32 -m comment --comment \"%s\" -j MARK --set-xmark 0x40/0x40", e.comment),
				fmt.Sprintf("-A POSTROUTING -m comment --comment \"%s\" -j RETURN", e.comment),
			}},
			[][]string{{"-A", "KUBE-VIP-EGRESS", "-s", "172.17.88.190/32", "-m", "comment", "--comment", e.comment, "-j", "MARK", "--set-xmark", "0x40/0x40"}, {"-A", "POSTROUTING", "-m", "comment", "--comment", e.comment, "-j", "RETURN"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := e.findRules(tt.args.rules); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("findRules() = \n%v, want \n%v", got, tt.want)
			}
		})
	}
}

func TestCountEgressSNATRules(t *testing.T) {
	rules := []string{
		fmt.Sprintf("-A POSTROUTING -s 10.0.0.2/32 -j SNAT --to-source 10.0.0.1 -m comment --comment \"%s-default\"", Comment),
		fmt.Sprintf("-A POSTROUTING -s 10.0.0.3/32 -j RETURN -m comment --comment \"%s-default\"", Comment),
		"-A POSTROUTING -s 10.0.0.4/32 -j SNAT --to-source 10.0.0.1 -m comment --comment \"other\"",
	}

	if got := countEgressSNATRules(rules); got != 1 {
		t.Fatalf("countEgressSNATRules() = %d, want 1", got)
	}
}

func TestNATTableUnavailable(t *testing.T) {
	missing := fmt.Errorf("running [ip6tables -t nat -S POSTROUTING]: exit status 3: ip6tables v1.8.10 (legacy): can't initialize ip6tables table `nat': Table does not exist (do you need to insmod?)")
	if !natTableUnavailable(missing) {
		t.Fatal("missing NAT table was not treated as unavailable")
	}
	noFamily := fmt.Errorf("running [ip6tables -t nat -S POSTROUTING]: exit status 3: ip6tables v1.8.10 (legacy): can't initialize ip6tables table `nat': Address family not supported by protocol")
	if !natTableUnavailable(noFamily) {
		t.Fatal("unsupported address family was not treated as unavailable")
	}
	if natTableUnavailable(fmt.Errorf("running [ip6tables -t nat -S POSTROUTING]: exit status 4: Another app is currently holding the xtables lock")) {
		t.Fatal("lock contention was treated as an unavailable NAT table")
	}
}

// writeFakeIptables installs a shell script answering --version and either
// printing a rule list or failing with the supplied stderr message.
func writeFakeIptables(t *testing.T, dir, name, version, rule, stderr string, exitCode int) {
	t.Helper()
	script := "#!/bin/sh\n"
	script += "if [ \"$1\" = \"--version\" ]; then echo '" + version + "'; exit 0; fi\n"
	if stderr != "" {
		script += "echo '" + stderr + "' >&2\n"
		script += "exit " + fmt.Sprint(exitCode) + "\n"
	} else {
		script += "echo '" + rule + "'\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil { //nolint:gosec // G306: the fake iptables script must be executable
		t.Fatal(err)
	}
}

// TestSetSNATRuleCountUnsupportedIPv6NAT covers an IPv4-only host where
// ip6tables exists but has no NAT table: the IPv4 count must still publish.
func TestSetSNATRuleCountUnsupportedIPv6NAT(t *testing.T) {
	dir := t.TempDir()
	rule := fmt.Sprintf("-A POSTROUTING -s 10.0.0.2/32 -j SNAT --to-source 10.0.0.1 -m comment --comment \"%s-default\"", Comment)
	writeFakeIptables(t, dir, "iptables-legacy", "iptables v1.8.10 (legacy)", rule, "", 0)
	writeFakeIptables(t, dir, "ip6tables-legacy", "ip6tables v1.8.10 (legacy)", "",
		"ip6tables v1.8.10 (legacy): can't initialize ip6tables table `nat': Table does not exist (do you need to insmod?)", 3)
	t.Setenv("PATH", dir)

	client, err := iptables.New()
	if err != nil {
		t.Fatal(err)
	}
	e := &Egress{ipTablesClient: client, comment: Comment + "-default"}
	metrics.EgressRules.Reset()
	t.Cleanup(metrics.EgressRules.Reset)

	e.setSNATRuleCount()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues(iptables.TableNat)); got != 1 {
		t.Fatalf("egress rules = %v, want the IPv4 rule to be counted", got)
	}
}

// TestSetSNATRuleCountTransientIPv6Error covers a transient ip6tables failure:
// the IPv4 count must still be published instead of leaving the gauge stale.
func TestSetSNATRuleCountTransientIPv6Error(t *testing.T) {
	dir := t.TempDir()
	rule := fmt.Sprintf("-A POSTROUTING -s 10.0.0.2/32 -j SNAT --to-source 10.0.0.1 -m comment --comment \"%s-default\"", Comment)
	writeFakeIptables(t, dir, "iptables-legacy", "iptables v1.8.10 (legacy)", rule, "", 0)
	writeFakeIptables(t, dir, "ip6tables-legacy", "ip6tables v1.8.10 (legacy)", "",
		"Another app is currently holding the xtables lock", 4)
	t.Setenv("PATH", dir)

	client, err := iptables.New()
	if err != nil {
		t.Fatal(err)
	}
	e := &Egress{ipTablesClient: client, comment: Comment + "-default"}
	metrics.EgressRules.Reset()
	t.Cleanup(metrics.EgressRules.Reset)

	e.setSNATRuleCount()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues(iptables.TableNat)); got != 1 {
		t.Fatalf("egress rules = %v, want the readable IPv4 rule count", got)
	}
}
