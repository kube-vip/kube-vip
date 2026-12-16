package kubevip

import "testing"

func TestEgressInternalEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		annotations        map[string]string
		egressWithNftables bool
		want               bool
	}{
		{name: "no annotations"},
		{name: "annotation unset", annotations: map[string]string{Egress: "true"}},
		{name: "empty", annotations: map[string]string{EgressInternal: ""}},
		{name: "only spaces", annotations: map[string]string{EgressInternal: "  "}},
		{name: "true", annotations: map[string]string{EgressInternal: "true"}, want: true},
		{name: "True", annotations: map[string]string{EgressInternal: "True"}, want: true},
		{name: "TRUE", annotations: map[string]string{EgressInternal: "TRUE"}, want: true},
		{name: "tRuE", annotations: map[string]string{EgressInternal: "tRuE"}, want: true},
		{name: "true with spaces", annotations: map[string]string{EgressInternal: " true "}, want: true},
		{name: "1", annotations: map[string]string{EgressInternal: "1"}, want: true},
		{name: "t", annotations: map[string]string{EgressInternal: "t"}, want: true},
		{name: "false", annotations: map[string]string{EgressInternal: "false"}},
		{name: "False", annotations: map[string]string{EgressInternal: "False"}},
		{name: "FALSE", annotations: map[string]string{EgressInternal: "FALSE"}},
		{name: "fAlSe", annotations: map[string]string{EgressInternal: "fAlSe"}},
		{name: "false with spaces", annotations: map[string]string{EgressInternal: " false "}},
		{name: "0", annotations: map[string]string{EgressInternal: "0"}},
		{name: "f", annotations: map[string]string{EgressInternal: "f"}},
		{name: "not a boolean", annotations: map[string]string{EgressInternal: "yes"}, want: true},
		{name: "global switch, no annotations", egressWithNftables: true, want: true},
		{name: "global switch, false", annotations: map[string]string{EgressInternal: "false"}, egressWithNftables: true, want: true},
		{name: "global switch, 0", annotations: map[string]string{EgressInternal: "0"}, egressWithNftables: true, want: true},
		{name: "global switch, true", annotations: map[string]string{EgressInternal: "true"}, egressWithNftables: true, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := EgressInternalEnabled(tt.annotations, tt.egressWithNftables); got != tt.want {
				t.Fatalf("EgressInternalEnabled(%v, %t) = %t, want %t", tt.annotations, tt.egressWithNftables, got, tt.want)
			}
		})
	}
}
