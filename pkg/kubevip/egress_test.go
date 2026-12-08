package kubevip

import "testing"

func TestEgressInternalEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{name: "no annotations"},
		{name: "annotation unset", annotations: map[string]string{Egress: "true"}},
		{name: "empty", annotations: map[string]string{EgressInternal: ""}},
		{name: "true", annotations: map[string]string{EgressInternal: "true"}, want: true},
		{name: "True", annotations: map[string]string{EgressInternal: "True"}, want: true},
		{name: "false", annotations: map[string]string{EgressInternal: "false"}},
		{name: "False", annotations: map[string]string{EgressInternal: "False"}},
		{name: "other value", annotations: map[string]string{EgressInternal: "yes"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := EgressInternalEnabled(tt.annotations); got != tt.want {
				t.Fatalf("EgressInternalEnabled(%v) = %t, want %t", tt.annotations, got, tt.want)
			}
		})
	}
}
