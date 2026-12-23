//go:build acme

package proxy

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/libdns/libdns"
	"github.com/miekg/dns"
)

// testDNS is the DNS of the ACME test: every name is an address of this
// machine except api.fw.test, which nothing answers, and TXT records are
// what its libdns side (a DNS provider's API, as serve gets one) wrote.
type testDNS struct {
	mu      sync.Mutex
	txt     map[string][]string // by lowercase FQDN
	written []string            // every name that ever got a TXT record
}

// startDNS serves on a free UDP and TCP port and returns its address.
func startDNS(t *testing.T) (*testDNS, string) {
	t.Helper()
	d := &testDNS{txt: map[string][]string{}}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*dns.Server{{PacketConn: pc, Handler: d}, {Listener: ln, Handler: d}} {
		go func() { _ = s.ActivateAndServe() }()
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return d, pc.LocalAddr().String()
}

// zoneOf is the zone of a test name: its last two labels.
func zoneOf(name string) string {
	l := dns.SplitDomainName(name)
	return dns.Fqdn(strings.Join(l[max(0, len(l)-2):], "."))
}

func (d *testDNS) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg).SetReply(r)
	m.Authoritative = true
	q := r.Question[0]
	name := strings.ToLower(q.Name)
	hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET}
	switch q.Qtype {
	case dns.TypeA:
		ip := net.IPv4(127, 0, 0, 1)
		if name == "api.fw.test." {
			ip = net.IPv4(203, 0, 113, 1)
		}
		m.Answer = append(m.Answer, &dns.A{Hdr: hdr, A: ip})
	case dns.TypeSOA:
		if name == zoneOf(name) {
			m.Answer = append(m.Answer, &dns.SOA{Hdr: hdr, Ns: "ns." + name, Mbox: "root." + name, Serial: 1, Refresh: 60, Retry: 60, Expire: 60, Minttl: 1})
		}
	case dns.TypeTXT:
		d.mu.Lock()
		for _, v := range d.txt[name] {
			m.Answer = append(m.Answer, &dns.TXT{Hdr: hdr, Txt: []string{v}})
		}
		d.mu.Unlock()
	}
	_ = w.WriteMsg(m) // the client went away
}

func (d *testDNS) AppendRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, rec := range recs {
		rr := rec.RR()
		name := strings.ToLower(dns.Fqdn(libdns.AbsoluteName(rr.Name, zone)))
		d.txt[name] = append(d.txt[name], strings.Trim(rr.Data, `"`))
		d.written = append(d.written, name)
	}
	return recs, nil
}

func (d *testDNS) DeleteRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, rec := range recs {
		rr := rec.RR()
		name := strings.ToLower(dns.Fqdn(libdns.AbsoluteName(rr.Name, zone)))
		d.txt[name] = slices.DeleteFunc(d.txt[name], func(v string) bool { return v == strings.Trim(rr.Data, `"`) })
		if len(d.txt[name]) == 0 {
			delete(d.txt, name)
		}
	}
	return recs, nil
}

// state returns the names that hold a TXT record now, and all that ever did.
func (d *testDNS) state() (left, written []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name := range d.txt {
		left = append(left, name)
	}
	return left, slices.Compact(slices.Sorted(slices.Values(d.written)))
}
