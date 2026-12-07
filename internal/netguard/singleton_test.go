package netguard

import (
	"net/http"
	"testing"
)

func TestDefaultTransportsAreSharedSingletons(t *testing.T) {
	s1 := SafeTransport(nil)
	s2 := SafeTransport(nil)
	if s1 != s2 {
		t.Fatal("SafeTransport(nil) returned distinct transports; want shared pooled singleton")
	}

	p1 := PublicTransport(nil)
	p2 := PublicTransport(nil)
	if p1 != p2 {
		t.Fatal("PublicTransport(nil) returned distinct transports; want shared pooled singleton")
	}

	n1 := NoProxyTransport()
	n2 := NoProxyTransport()
	if n1 != n2 {
		t.Fatal("NoProxyTransport() returned distinct transports; want shared pooled singleton")
	}
	nt, ok := n1.(*http.Transport)
	if !ok {
		t.Fatalf("NoProxyTransport() = %T, want *http.Transport", n1)
	}
	if nt.Proxy != nil {
		t.Error("NoProxyTransport() kept Proxy; must strip env proxy")
	}
}
