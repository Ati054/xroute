package policydns

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

type largeTXTUpstream struct{ calls atomic.Int32 }

func (u *largeTXTUpstream) exchange(_ context.Context, query []byte) ([]byte, error) {
	u.calls.Add(1)
	var request dns.Msg
	if err := request.Unpack(query); err != nil {
		return nil, err
	}
	response := new(dns.Msg).SetReply(&request)
	chunk := strings.Repeat("x", 240)
	response.Answer = []dns.RR{&dns.TXT{
		Hdr: dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
		Txt: []string{chunk, chunk, chunk, chunk},
	}}
	if opt := request.IsEdns0(); opt != nil {
		response.SetEdns0(1232, opt.Do())
	}
	return response.Pack()
}

func (*largeTXTUpstream) close() {}

func TestPolicyListenersLimitUDPAndKeepFullAnswerForTCP(t *testing.T) {
	upstream := &largeTXTUpstream{}
	s := burstService(context.Background(), upstream, 2, time.Second)
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = udp.Close()
		t.Fatal(err)
	}
	s.wait.Add(2)
	go s.serveUDP("lane", udp)
	go s.serveTCP("lane", tcp)
	defer func() { _ = udp.Close(); _ = tcp.Close(); s.wait.Wait() }()
	for _, size := range []uint16{0, 512, 800, 1232} {
		request := new(dns.Msg).SetQuestion("large.example.", dns.TypeTXT)
		if size > 0 {
			request.SetEdns0(size, true)
		}
		// First UDP exchange goes upstream, second uses the cache. Port 53
		// over TCP must still see the complete original RRset from that cache.
		for _, network := range []string{"udp", "udp", "tcp"} {
			address := udp.LocalAddr().String()
			if network == "tcp" {
				address = tcp.Addr().String()
			}
			request.Id++
			answer, _, err := (&dns.Client{Net: network, Timeout: time.Second}).Exchange(request, address)
			if err != nil {
				t.Fatal(err)
			}
			wantTC := network == "udp" && size < 1232
			if answer.Truncated != wantTC || answer.Id != request.Id || len(answer.Question) != 1 ||
				answer.Question[0] != request.Question[0] || (answer.IsEdns0() != nil) != (size != 0) {
				t.Fatalf("%s/%d: invalid reply %v", network, size, answer)
			}
			if network == "udp" && answer.Len() > max(int(size), dns.MinMsgSize) {
				t.Fatalf("oversized UDP answer: %d bytes for %d", answer.Len(), size)
			}
			if !wantTC && (len(answer.Answer) != 1 || len(answer.Answer[0].(*dns.TXT).Txt) != 4) {
				t.Fatalf("%s/%d: incomplete answer", network, size)
			}
		}
	}
	if calls := upstream.calls.Load(); calls != 4 {
		t.Fatalf("upstream calls=%d, want one per distinct EDNS query", calls)
	}
}

func TestCacheLifetimeOfAliasedAnswer(t *testing.T) {
	alias, _ := dns.NewRR("a.example. 250 IN CNAME end.example.")
	target, _ := dns.NewRR("end.example. 25 IN A 192.0.2.1")
	soa, _ := dns.NewRR("example. 30 IN SOA ns.example. hostmaster.example. 1 2 3 4 5")
	for _, tc := range []struct {
		name        string
		rcode       int
		qtype       uint16
		answer      []dns.RR
		soa         bool
		wantSeconds int
	}{
		{"NXDOMAIN", dns.RcodeNameError, dns.TypeA, []dns.RR{alias}, true, 5},
		{"NXDOMAIN without SOA", dns.RcodeNameError, dns.TypeA, []dns.RR{alias}, false, 0},
		{"NODATA", dns.RcodeSuccess, dns.TypeAAAA, []dns.RR{alias}, true, 5},
		{"NODATA without SOA", dns.RcodeSuccess, dns.TypeAAAA, []dns.RR{alias}, false, 0},
		{"positive chain", dns.RcodeSuccess, dns.TypeA, []dns.RR{alias, target}, false, 25},
		{"explicit CNAME", dns.RcodeSuccess, dns.TypeCNAME, []dns.RR{alias}, false, 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := new(dns.Msg).SetQuestion("a.example.", tc.qtype)
			m.Response, m.Rcode, m.Answer = true, tc.rcode, tc.answer
			if tc.soa {
				m.Ns = []dns.RR{soa}
			}
			wire, err := m.Pack()
			if err != nil {
				t.Fatal(err)
			}
			if ttl := responseTTL(wire); ttl != time.Duration(tc.wantSeconds)*time.Second {
				t.Errorf("TTL = %s, want %d seconds", ttl, tc.wantSeconds)
			}
		})
	}
}

func TestDNSServiceInstancePreservesLabelBoundaries(t *testing.T) {
	const instance = `Living\.Room._ipp._tcp.example.`
	const separateLabels = "Living.Room._ipp._tcp.example."
	query := func(name string) []byte {
		m := new(dns.Msg).SetQuestion(name, dns.TypeSRV)
		m.Id = 42
		wire, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	service := query(instance)
	if !replayableDNSQuery(service) {
		t.Fatal("ordinary DNS-SD query cannot retry")
	}
	rules := &lane{final: "wan", suffix: map[string]ruleDecision{
		"_ipp._tcp.example":      {order: 2, server: "lan"},
		"room._ipp._tcp.example": {order: 1, server: "printer-room"},
	}}
	for _, tc := range []struct{ name, route string }{
		{instance, "lan"},
		{separateLabels, "printer-room"},
	} {
		wire := query(tc.name)
		name, err := questionName(wire)
		if err != nil {
			t.Fatal(err)
		}
		if target, _ := rules.target(name); target != tc.route {
			t.Errorf("%s routed to %s, want %s", tc.name, target, tc.route)
		}
		wire[2] |= 0x80
		same := tc.name == instance
		if matchingQuestion(service, wire) != same {
			t.Errorf("incorrect question identity for %s", tc.name)
		}
		wire[2] |= 0x02
		if truncatedDNSReply(service, wire) != same {
			t.Errorf("incorrect truncated response match for %s", tc.name)
		}
	}
}

func TestCachePreservesResourceDataAndEDNS(t *testing.T) {
	for _, rrText := range []string{
		"A 192.0.2.1", "AAAA 2001:db8::1", "TXT \"hello\"",
		"MX 10 mail.example.", "SRV 1 5 443 service.example.", "PTR host.example.",
		"HTTPS 1 . alpn=h2", "SVCB 1 service.example. port=443",
		"DNSKEY 257 3 8 AQID", "DS 1 8 2 AABBCCDD",
		"RRSIG A 8 1 120 20300101000000 20200101000000 12345 example. AQID",
		"TYPE65400 \\# 3 ABCDEF",
	} {
		t.Run(strings.Fields(rrText)[0], func(t *testing.T) {
			rr, err := dns.NewRR("record.example. 120 IN " + rrText)
			if err != nil {
				t.Fatal(err)
			}
			query := new(dns.Msg).SetQuestion(rr.Header().Name, rr.Header().Rrtype)
			query.SetEdns0(1232, true)
			q, err := query.Pack()
			if err != nil {
				t.Fatal(err)
			}
			answer := new(dns.Msg).SetReply(query)
			answer.SetEdns0(1232, true)
			answer.AuthenticatedData = true
			answer.Answer = []dns.RR{rr}
			wire, err := answer.Pack()
			if err != nil {
				t.Fatal(err)
			}
			if !matchingQuestion(q, wire) || responseTTL(wire) != 120*time.Second {
				t.Fatal("wire response failed validation or cache lifetime check")
			}
			cached := cachedResponse(wire, []byte{0x12, 0x34}, 10*time.Second, 0)
			answer.Id = 0x1234
			rr.Header().Ttl = 110
			want, err := answer.Pack()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(cached, want) {
				t.Fatal("wire response changed beyond the transaction ID and TTL")
			}
		})
	}
}
