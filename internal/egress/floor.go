package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// ErrFloor means the host egress floor (Layer 2, table inet
// hanrel_host_egress) does not work, or that this cannot be told. Its text is
// for the log and the server's owner; teams see deploy.ErrPaused.
var ErrFloor = errors.New("the host egress floor is not in place, so containers could reach services on this server's own addresses")

// FloorRepair restores the floor: for the server's owner and its log only.
const FloorRepair = "on the server, run: sudo systemctl reload-or-restart hanrel-egress"

const floorDial = 3 * time.Second

// Floor tests the floor by what it does, because listing the host's tables
// takes root: hanrel runs as the uid the floor matches, and the floor refuses
// that uid every new connection to the host's own addresses. So Floor listens
// on one of them and dials it. Refused is good; connected means the floor is
// gone. It does this for one IPv4 and one IPv6 address, as far as the host
// has them, and returns those it tested.
func Floor(ctx context.Context) ([]netip.Addr, error) {
	addrs, err := ownAddrs()
	if err != nil {
		return nil, fmt.Errorf("%w (own addresses: %w)", ErrFloor, err)
	}
	return floor(ctx, addrs, probe, time.Second)
}

// floor is Floor over addrs. A probe that connects is repeated after again:
// a firewall reload may replace the table for a moment.
func floor(ctx context.Context, addrs []netip.Addr, probe func(context.Context, netip.Addr) error, again time.Duration) ([]netip.Addr, error) {
	var tested []netip.Addr
	for _, v4 := range []bool{true, false} {
		for _, a := range addrs {
			if a.Is4() != v4 {
				continue
			}
			err := probe(ctx, a)
			if errors.Is(err, errConnected) {
				select {
				case <-ctx.Done():
					return tested, ctx.Err()
				case <-time.After(again):
				}
				err = probe(ctx, a)
			}
			if errors.Is(err, errNoListen) {
				continue // an address on its way in or out: try the next one
			}
			if err != nil {
				return tested, fmt.Errorf("%w (%s: %w)", ErrFloor, a, err)
			}
			tested = append(tested, a)
			break // the rule matches every own address alike
		}
	}
	if len(tested) == 0 {
		return nil, fmt.Errorf("%w (this host has no address to test it on)", ErrFloor)
	}
	return tested, nil
}

var (
	errConnected = errors.New("a connection from hanrel's own uid was not refused")
	errNoListen  = errors.New("cannot listen")
)

// probe returns nil when a connection to a is refused although something
// listens there. The listener lives for that moment and accepts nothing.
func probe(ctx context.Context, a netip.Addr) error {
	ln, err := net.Listen("tcp", netip.AddrPortFrom(a, 0).String())
	if err != nil {
		return fmt.Errorf("%w: %w", errNoListen, err)
	}
	defer func() { _ = ln.Close() }() // nothing was accepted
	d := net.Dialer{Timeout: floorDial}
	c, err := d.DialContext(ctx, "tcp", ln.Addr().String())
	switch {
	case err == nil:
		_ = c.Close() // only opened to see that it can be
		return errConnected
	case errors.Is(err, syscall.ECONNREFUSED):
		return nil
	}
	return fmt.Errorf("neither refused nor connected, so something else filters it: %w", err)
}

// ownAddrs are the host's addresses the floor covers: not loopback, and not
// link-local ones, which need an interface to dial.
func ownAddrs() ([]netip.Addr, error) {
	ifs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, i := range ifs {
		p, err := netip.ParsePrefix(i.String())
		if err != nil {
			continue
		}
		if a := p.Addr().Unmap(); a.IsGlobalUnicast() {
			out = append(out, a)
		}
	}
	return out, nil
}
