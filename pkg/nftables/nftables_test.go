package nftables

import (
	"errors"
	"testing"

	googlenftables "github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/kube-vip/kube-vip/pkg/metrics"
	"github.com/mdlayher/netlink"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestEgressTableName(t *testing.T) {
	tests := []struct {
		name     string
		baseName string
		ipv6     bool
		want     string
	}{
		{name: "default IPv4", want: "kube_vip_v4"},
		{name: "default IPv6", ipv6: true, want: "kube_vip_v6"},
		{name: "release IPv4", baseName: "kube_vip_release_a", want: "kube_vip_release_a_v4"},
		{name: "namespace IPv6", baseName: "kube-vip-networking", ipv6: true, want: "kube-vip-networking_v6"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := egressTableName(tt.baseName, tt.ipv6); got != tt.want {
				t.Fatalf("egressTableName(%q, %t) = %q, want %q", tt.baseName, tt.ipv6, got, tt.want)
			}
		})
	}
}

func TestGetEgressTable(t *testing.T) {
	table := GetEgressTable(false, "release_a")
	if table.Name != "release_a_v4" {
		t.Fatalf("table name = %q, want %q", table.Name, "release_a_v4")
	}
}

func TestEgressTableBaseName(t *testing.T) {
	if got := EgressTableBaseName(""); got != DefaultEgressTableName {
		t.Fatalf("EgressTableBaseName(\"\") = %q, want %q", got, DefaultEgressTableName)
	}
	if got := EgressTableBaseName("release_a"); got != "release_a" {
		t.Fatalf("EgressTableBaseName(\"release_a\") = %q, want %q", got, "release_a")
	}
}

func TestEgressTableBaseNameForInstance(t *testing.T) {
	if got := EgressTableBaseNameForInstance(""); got != DefaultEgressTableName {
		t.Fatalf("EgressTableBaseNameForInstance(\"\") = %q, want %q", got, DefaultEgressTableName)
	}
	if got := EgressTableBaseNameForInstance("release_a"); got != "kube_vip_release_a" {
		t.Fatalf("EgressTableBaseNameForInstance(\"release_a\") = %q, want %q", got, "kube_vip_release_a")
	}
}

func TestEgressTableNameForInstance(t *testing.T) {
	baseName := EgressTableBaseNameForInstance("release_a")
	if got := egressTableName(baseName, false); got != "kube_vip_release_a_v4" {
		t.Fatalf("IPv4 table name = %q, want %q", got, "kube_vip_release_a_v4")
	}
	if got := egressTableName(baseName, true); got != "kube_vip_release_a_v6" {
		t.Fatalf("IPv6 table name = %q, want %q", got, "kube_vip_release_a_v6")
	}
}

func TestShouldDeleteSNATChain(t *testing.T) {
	tests := []struct {
		name      string
		chain     *googlenftables.Chain
		keepTable string
		want      bool
	}{
		{
			name: "stale table for matching Service UID",
			chain: &googlenftables.Chain{
				Name:  "kube_vip_snat_service-a",
				Table: &googlenftables.Table{Name: "release_a_v4"},
			},
			keepTable: "release_b_v4",
			want:      true,
		},
		{
			name: "current table for matching Service UID",
			chain: &googlenftables.Chain{
				Name:  "kube_vip_snat_service-a",
				Table: &googlenftables.Table{Name: "release_b_v4"},
			},
			keepTable: "release_b_v4",
			want:      false,
		},
		{
			name: "different Service UID in stale table",
			chain: &googlenftables.Chain{
				Name:  "kube_vip_snat_service-b",
				Table: &googlenftables.Table{Name: "release_a_v4"},
			},
			keepTable: "release_b_v4",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldDeleteSNATChain(tt.chain, "kube_vip_snat_service-a", tt.keepTable); got != tt.want {
				t.Fatalf("shouldDeleteSNATChain() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestBuildSNATRules(t *testing.T) {
	tests := []struct {
		name             string
		destinationPorts string
		allowedCIDRs     []string
		ipv6             bool
		tableName        string
		wantTableName    string
		wantRules        int
		wantPortSets     bool
	}{
		{
			name:      "no filters",
			wantRules: 1,
		},
		{
			name:         "multiple allowed CIDRs without destination ports",
			allowedCIDRs: []string{"198.51.100.0/24", "203.0.113.0/24"},
			wantRules:    2,
		},
		{
			name:             "multiple protocols without allowed CIDRs",
			destinationPorts: "tcp:5060,udp:5060",
			wantRules:        2,
			wantPortSets:     true,
		},
		{
			name:             "multiple allowed CIDRs with a destination port",
			destinationPorts: "tcp:5060",
			allowedCIDRs:     []string{"198.51.100.0/24", "203.0.113.0/24"},
			wantRules:        2,
			wantPortSets:     true,
		},
		{
			name:             "IPv6 custom table with multiple CIDRs and protocols",
			destinationPorts: "tcp:5060,udp:5060,sctp:5060",
			allowedCIDRs:     []string{"2001:db8:1::/64", "2001:db8:2::/64"},
			ipv6:             true,
			tableName:        "kube_vip_test",
			wantTableName:    "kube_vip_test_v6",
			wantRules:        6,
			wantPortSets:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podIP, vipIP := "10.244.0.10", "192.0.2.10"
			if tt.ipv6 {
				podIP, vipIP = "fd00::10", "2001:db8::10"
			}

			conn, err := googlenftables.New()
			if err != nil {
				t.Fatalf("failed to create nftables connection: %v", err)
			}
			rules, err := buildSNATRules(
				conn,
				podIP,
				vipIP,
				"service-uid",
				tt.destinationPorts,
				nil,
				tt.allowedCIDRs,
				tt.ipv6,
				tt.tableName,
			)
			if err != nil {
				t.Fatalf("buildSNATRules() returned an error: %v", err)
			}
			if len(rules) != tt.wantRules {
				t.Fatalf("buildSNATRules() returned %d rules, want %d", len(rules), tt.wantRules)
			}

			setIDs := make(map[uint32]struct{}, len(rules))
			for i, rule := range rules {
				if tt.wantTableName != "" && rule.Table.Name != tt.wantTableName {
					t.Errorf("rule %d uses table %q, want %q", i, rule.Table.Name, tt.wantTableName)
				}

				portSetID, hasPortSet := destinationPortSetID(t, rule)
				if hasPortSet != tt.wantPortSets {
					t.Errorf("rule %d destination-port set presence = %t, want %t", i, hasPortSet, tt.wantPortSets)
				}
				if !hasPortSet {
					continue
				}
				if portSetID == 0 {
					t.Fatalf("rule %d has a destination-port set with ID 0", i)
				}
				if _, exists := setIDs[portSetID]; exists {
					t.Fatalf("destination-port set ID %d is reused by multiple rules", portSetID)
				}
				setIDs[portSetID] = struct{}{}
			}
		})
	}
}

func destinationPortSetID(t *testing.T, rule *googlenftables.Rule) (uint32, bool) {
	t.Helper()

	for i, expression := range rule.Exprs {
		payload, ok := expression.(*expr.Payload)
		if !ok || payload.Base != expr.PayloadBaseTransportHeader || payload.Offset != 2 || payload.Len != 2 {
			continue
		}
		if i+1 >= len(rule.Exprs) {
			t.Fatal("destination-port payload is not followed by a lookup expression")
		}
		lookup, ok := rule.Exprs[i+1].(*expr.Lookup)
		if !ok {
			t.Fatal("destination-port payload is not followed by a lookup expression")
		}
		return lookup.SetID, true
	}

	return 0, false
}

type fakeRulesetReader struct {
	chainsByFamily map[googlenftables.TableFamily][]*googlenftables.Chain
	rulesByChain   map[string][]*googlenftables.Rule
	listCalls      int
	getRulesCalls  int
	listErr        error
	getRulesErr    error
	onGetRules     func(chain string)
}

func (f *fakeRulesetReader) ListChainsOfTableFamily(family googlenftables.TableFamily) ([]*googlenftables.Chain, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.chainsByFamily[family], nil
}

func (f *fakeRulesetReader) GetRules(t *googlenftables.Table, c *googlenftables.Chain) ([]*googlenftables.Rule, error) {
	f.getRulesCalls++
	// Snapshot before the hook so a mutation during the read is not observed by
	// this read, mirroring a real ruleset dump that started earlier.
	rules := f.rulesByChain[t.Name+"/"+c.Name]
	if f.onGetRules != nil {
		f.onGetRules(c.Name)
	}
	if f.getRulesErr != nil {
		return nil, f.getRulesErr
	}
	return rules, nil
}

func (f *fakeRulesetReader) CloseLasting() error { return nil }

func resetEgressRulesTestState(t *testing.T) {
	t.Helper()
	previousReader := openNFTRulesetReader
	previousConn := newNFTablesConn
	metrics.EgressRules.Reset()
	egressRulesDirtyMu.Lock()
	clear(egressRulesDirty)
	egressRulesDirtyMu.Unlock()
	t.Cleanup(func() {
		openNFTRulesetReader = previousReader
		newNFTablesConn = previousConn
		metrics.EgressRules.Reset()
		egressRulesDirtyMu.Lock()
		clear(egressRulesDirty)
		egressRulesDirtyMu.Unlock()
	})
}

func TestEgressRulesGaugeCountedAtScrapeTime(t *testing.T) {
	resetEgressRulesTestState(t)

	tableV4 := &googlenftables.Table{Name: "kube_vip_v4", Family: googlenftables.TableFamilyIPv4}
	otherTable := &googlenftables.Table{Name: "other_v4", Family: googlenftables.TableFamilyIPv4}
	reader := &fakeRulesetReader{
		chainsByFamily: map[googlenftables.TableFamily][]*googlenftables.Chain{
			googlenftables.TableFamilyIPv4: {
				{Table: tableV4, Name: "kube_vip_snat_svc-1"},
				{Table: tableV4, Name: "kube_vip_snat_svc-2"},
				{Table: tableV4, Name: "unrelated_chain"},
				{Table: otherTable, Name: "kube_vip_snat_svc-other"},
			},
		},
		rulesByChain: map[string][]*googlenftables.Rule{
			"kube_vip_v4/kube_vip_snat_svc-1": {{}, {}},
			"kube_vip_v4/kube_vip_snat_svc-2": {{}},
		},
	}
	openNFTRulesetReader = func() (nftRulesetReader, error) { return reader, nil }

	// Three Service mutations in one table must not read the ruleset.
	for range 3 {
		markEgressRulesDirty("kube_vip_v4", false)
	}
	if reader.listCalls != 0 || reader.getRulesCalls != 0 {
		t.Fatalf("mutations read the ruleset synchronously: list=%d getRules=%d", reader.listCalls, reader.getRulesCalls)
	}

	// A scrape scans the family once and each SNAT chain once.
	refreshEgressRulesGauges()
	if reader.listCalls != 1 || reader.getRulesCalls != 2 {
		t.Fatalf("scrape reads: list=%d getRules=%d, want 1/2", reader.listCalls, reader.getRulesCalls)
	}
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues("kube_vip_v4")); got != 3 {
		t.Fatalf("kube_vip_egress_rules = %v, want 3", got)
	}

	// A scrape without mutations performs no reads.
	refreshEgressRulesGauges()
	if reader.listCalls != 1 || reader.getRulesCalls != 2 {
		t.Fatalf("clean scrape performed reads: list=%d getRules=%d", reader.listCalls, reader.getRulesCalls)
	}
}

func TestEgressRulesGaugeKeepsSnapshotOnReadError(t *testing.T) {
	resetEgressRulesTestState(t)

	table := &googlenftables.Table{Name: "kube_vip_v4", Family: googlenftables.TableFamilyIPv4}
	reader := &fakeRulesetReader{
		chainsByFamily: map[googlenftables.TableFamily][]*googlenftables.Chain{
			googlenftables.TableFamilyIPv4: {{Table: table, Name: "kube_vip_snat_svc-1"}},
		},
		rulesByChain: map[string][]*googlenftables.Rule{
			"kube_vip_v4/kube_vip_snat_svc-1": {{}, {}},
		},
	}
	openNFTRulesetReader = func() (nftRulesetReader, error) { return reader, nil }

	markEgressRulesDirty("kube_vip_v4", false)
	refreshEgressRulesGauges()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues("kube_vip_v4")); got != 2 {
		t.Fatalf("initial snapshot = %v, want 2", got)
	}

	// A failed read keeps the previous value and retries on the next scrape.
	reader.getRulesErr = errors.New("netlink busy")
	markEgressRulesDirty("kube_vip_v4", false)
	refreshEgressRulesGauges()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues("kube_vip_v4")); got != 2 {
		t.Fatalf("snapshot overwritten on read error: got %v, want 2", got)
	}

	reader.getRulesErr = nil
	reader.rulesByChain["kube_vip_v4/kube_vip_snat_svc-1"] = []*googlenftables.Rule{{}, {}, {}}
	refreshEgressRulesGauges()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues("kube_vip_v4")); got != 3 {
		t.Fatalf("snapshot after retry = %v, want 3", got)
	}
}

func TestEgressRulesGaugeDropsEmptySeries(t *testing.T) {
	resetEgressRulesTestState(t)

	reader := &fakeRulesetReader{
		chainsByFamily: map[googlenftables.TableFamily][]*googlenftables.Chain{},
	}
	openNFTRulesetReader = func() (nftRulesetReader, error) { return reader, nil }

	metrics.SetEgressRules("kube_vip_v4", 1)
	markEgressRulesDirty("kube_vip_v4", false)
	refreshEgressRulesGauges()

	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics.EgressRules)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather(): %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("empty table series remains: %v", families)
	}
}

func TestEgressRulesGaugeMutationDuringScrapeStaysDirty(t *testing.T) {
	resetEgressRulesTestState(t)

	table := &googlenftables.Table{Name: "kube_vip_v4", Family: googlenftables.TableFamilyIPv4}
	reader := &fakeRulesetReader{
		chainsByFamily: map[googlenftables.TableFamily][]*googlenftables.Chain{
			googlenftables.TableFamilyIPv4: {{Table: table, Name: "kube_vip_snat_svc-1"}},
		},
		rulesByChain: map[string][]*googlenftables.Rule{
			"kube_vip_v4/kube_vip_snat_svc-1": {{}},
		},
	}
	openNFTRulesetReader = func() (nftRulesetReader, error) { return reader, nil }

	marked := false
	reader.onGetRules = func(string) {
		if !marked {
			marked = true
			reader.rulesByChain["kube_vip_v4/kube_vip_snat_svc-1"] = []*googlenftables.Rule{{}, {}, {}}
			markEgressRulesDirty("kube_vip_v4", false)
		}
	}

	markEgressRulesDirty("kube_vip_v4", false)
	refreshEgressRulesGauges()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues("kube_vip_v4")); got != 1 {
		t.Fatalf("first snapshot = %v, want 1", got)
	}
	// The mutation that arrived during the read is picked up next time.
	refreshEgressRulesGauges()
	if got := testutil.ToFloat64(metrics.EgressRules.WithLabelValues("kube_vip_v4")); got != 3 {
		t.Fatalf("follow-up snapshot = %v, want 3", got)
	}
}

func TestAddSNATRulesDoesNotScanRuleset(t *testing.T) {
	resetEgressRulesTestState(t)

	flushErr := errors.New("mocked netlink flush failure")
	newNFTablesConn = func() (*googlenftables.Conn, error) {
		return googlenftables.New(googlenftables.WithTestDial(func([]netlink.Message) ([]netlink.Message, error) {
			return nil, flushErr
		}))
	}
	openNFTRulesetReader = func() (nftRulesetReader, error) {
		t.Error("ruleset read during a mutation")
		return nil, errors.New("unexpected ruleset read")
	}

	if _, err := AddSNATRules("10.244.0.10", "192.0.2.10", "svc-uid", "", nil, nil, false, ""); !errors.Is(err, flushErr) {
		t.Fatalf("AddSNATRules() error = %v, want %v", err, flushErr)
	}
	egressRulesDirtyMu.Lock()
	dirty := len(egressRulesDirty)
	egressRulesDirtyMu.Unlock()
	if dirty != 0 {
		t.Fatalf("failed AddSNATRules marked %d tables dirty, want 0", dirty)
	}
}
