package kubevip

import (
	"strconv"
	"strings"
)

// EgressInternalEnabled reports whether the internal (nftables) egress
// implementation is used. It always is when egressWithNftables, the global
// switch, is on. Otherwise the kube-vip.io/egress-internal annotation decides:
// an unset or empty value leaves it off, a boolean value (ignoring surrounding
// spaces and case) turns it on or off, and any other value turns it on.
func EgressInternalEnabled(annotations map[string]string, egressWithNftables bool) bool {
	if egressWithNftables {
		return true
	}
	value := strings.ToLower(strings.TrimSpace(annotations[EgressInternal]))
	if value == "" {
		return false
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return true
	}
	return enabled
}
