package validate

import (
	"strings"
	"testing"
)

func TestDomain(t *testing.T) {
	for _, ok := range []string{"example.com", "www.example.com", "a-b.c.example.co.uk", "xn--bcher-kva.example", "shop.xn--p1ai", "my-git-server.example.com"} {
		if err := Domain(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	long := strings.Repeat(strings.Repeat("a", 60)+".", 4) + "com"
	for _, bad := range []string{"", "localhost", "Example.com", "example.com.", "*.example.com", "10.0.0.1", "1.2.3.4.5", "::1", "a..com", "-a.com", "a-.com", "_x.example.com", "example.com:80", "example.com/x", "exa mple.com", "example.c", "example.com\n", long} {
		if Domain(bad) == nil {
			t.Errorf("%q allowed", bad)
		}
	}
}

func TestUnder(t *testing.T) {
	for host, want := range map[string]bool{"ex.com": true, "a.ex.com": true, "a.b.ex.com": true, "notex.com": false, "ex.com.evil.org": false, "com": false} {
		if Under(host, "ex.com") != want {
			t.Errorf("Under(%q) != %v", host, want)
		}
	}
}
