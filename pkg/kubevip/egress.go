package kubevip

import "strings"

// EgressInternalEnabled reports whether the kube-vip.io/egress-internal
// annotation asks for the internal (nftables) egress implementation. An unset
// annotation or an explicit "false" (in any case) leaves it off.
func EgressInternalEnabled(annotations map[string]string) bool {
	value := annotations[EgressInternal]
	return value != "" && !strings.EqualFold(value, "false")
}
