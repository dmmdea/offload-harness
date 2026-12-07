package netguard

import (
	"net/netip"
	"testing"
)

func TestCheckPublicAddrRejectsZonedIPv6(t *testing.T) {
	for _, raw := range []string{"fe80::1%eth0", "2001:4860:4860::8888%eth0"} {
		a, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", raw, err)
		}
		if err := checkPublicAddr(a); err == nil {
			t.Errorf("checkPublicAddr(%q) = nil, want zoned address refusal", raw)
		}
		if tailnetAddrAllowed(a) {
			t.Errorf("tailnetAddrAllowed(%q) = true, want false for zoned address", raw)
		}
	}
}
