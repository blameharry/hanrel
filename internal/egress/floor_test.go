package egress

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestFloor(t *testing.T) {
	v4a, v4b, v6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::1")
	other := errors.New("i/o timeout")
	for name, c := range map[string]struct {
		addrs  []netip.Addr
		probes map[netip.Addr][]error // answers in order, the last one repeats
		tested []netip.Addr
		bad    string // "" is in place
	}{
		"both families refused":            {[]netip.Addr{v6, v4a, v4b}, nil, []netip.Addr{v4a, v6}, ""},
		"private or public IPv4 only":      {[]netip.Addr{v4a}, nil, []netip.Addr{v4a}, ""},
		"gone":                             {[]netip.Addr{v4a, v6}, map[netip.Addr][]error{v4a: {errConnected}}, nil, "not refused"},
		"gone for IPv6 only":               {[]netip.Addr{v4a, v6}, map[netip.Addr][]error{v6: {errConnected}}, []netip.Addr{v4a}, "not refused"},
		"gone for a moment, during reload": {[]netip.Addr{v4a}, map[netip.Addr][]error{v4a: {errConnected, nil}}, []netip.Addr{v4a}, ""},
		"another firewall drops it":        {[]netip.Addr{v4a}, map[netip.Addr][]error{v4a: {other}}, nil, "timeout"},
		"first address cannot be used yet": {[]netip.Addr{v4a, v4b}, map[netip.Addr][]error{v4a: {errNoListen}}, []netip.Addr{v4b}, ""},
		"no address":                       {nil, nil, nil, "no address"},
	} {
		n := map[netip.Addr]int{}
		tested, err := floor(context.Background(), c.addrs, func(_ context.Context, a netip.Addr) error {
			ans := c.probes[a]
			if len(ans) == 0 {
				return nil
			}
			i := min(n[a], len(ans)-1)
			n[a]++
			return ans[i]
		}, 0)
		if !slices.Equal(tested, c.tested) || (err == nil) != (c.bad == "") {
			t.Errorf("%s: tested %v, %v", name, tested, err)
		}
		if err != nil && (!errors.Is(err, ErrFloor) || !strings.Contains(err.Error(), c.bad)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Without a floor (no test machine has one for this uid on loopback) the
// real probe connects; nothing listening elsewhere is not mistaken for one.
func TestProbeConnects(t *testing.T) {
	if err := probe(context.Background(), netip.MustParseAddr("127.0.0.1")); !errors.Is(err, errConnected) {
		t.Fatalf("probe = %v, want errConnected", err)
	}
	if err := probe(context.Background(), netip.MustParseAddr("192.0.2.1")); !errors.Is(err, errNoListen) {
		t.Fatalf("an address that is not ours = %v", err)
	}
	addrs, err := ownAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if a.IsLoopback() || a.IsLinkLocalUnicast() || net.IP(a.AsSlice()).IsUnspecified() {
			t.Errorf("own address %s", a)
		}
	}
}
