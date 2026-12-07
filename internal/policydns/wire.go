package policydns

import (
	"bytes"
	"encoding/binary"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"
)

// A response arriving at a resolver's request socket must never receive a
// response of its own, including when the rest of its header is incomplete.
func dnsResponsePacket(message []byte) bool {
	return len(message) >= 3 && message[2]&0x80 != 0
}

// Read the EDNS header without unpacking or copying the client options. This
// also runs on the overload path, before a query worker becomes available.
func requestEDNS(query []byte) (dnsmessage.ResourceHeader, bool) {
	var opt dnsmessage.ResourceHeader
	if len(query) < 12 || len(query) > maxDNSMessage || binary.BigEndian.Uint16(query[10:12]) == 0 {
		return opt, false
	}
	var p dnsmessage.Parser
	if _, err := p.Start(query); err != nil || p.SkipAllQuestions() != nil ||
		p.SkipAllAnswers() != nil || p.SkipAllAuthorities() != nil {
		return opt, false
	}
	found := false
	for {
		h, err := p.AdditionalHeader()
		if err == dnsmessage.ErrSectionDone {
			return opt, found
		}
		if err != nil || p.SkipAdditional() != nil {
			return opt, false
		}
		if h.Type == dnsmessage.TypeOPT {
			if found || h.Name.Length != 1 || h.Name.Data[0] != '.' || byte(h.TTL>>16) != 0 {
				return opt, false
			}
			opt, found = h, true
		}
	}
}

// Only the downstream UDP exchange is size limited. Keep the upstream answer
// intact so that TCP retries and other listeners can use the cached wire data.
func udpClientAnswer(query, answer []byte) []byte {
	if len(answer) <= dns.MinMsgSize {
		return answer
	}
	opt, edns := requestEDNS(query)
	// IPv4's maximum UDP payload is smaller than the largest DNS TCP frame.
	limit := dns.MinMsgSize
	if edns {
		limit = min(max(dns.MinMsgSize, int(opt.Class)), 65507)
	}
	if len(answer) <= limit {
		return answer
	}
	var original dns.Msg
	if err := original.Unpack(answer); err != nil {
		return dnsErrorReply(query, dns.RcodeServerFailure)
	}
	reply := dns.Msg{MsgHdr: original.MsgHdr, Question: original.Question}
	reply.Truncated = true
	if edns {
		// Truncated EDNS replies carry an OPT, including the extended RCODE.
		if upstreamOPT := original.IsEdns0(); upstreamOPT != nil {
			reply.Extra = []dns.RR{&dns.OPT{Hdr: upstreamOPT.Hdr}}
		} else {
			reply.SetEdns0(uint16(limit), opt.TTL&0x8000 != 0)
		}
	}
	wire, err := reply.Pack()
	if err != nil {
		return dnsErrorReply(query, dns.RcodeServerFailure)
	}
	return wire
}

// Walk every declared section without allocating resource records. In
// particular, QDCOUNT=0 is valid for header-only and EDNS DNS probes.
func validDNSWire(message []byte) bool {
	if len(message) < 12 || len(message) > maxDNSMessage {
		return false
	}
	var parser dnsmessage.Parser
	if _, err := parser.Start(message); err != nil {
		return false
	}
	if parser.SkipAllQuestions() != nil || parser.SkipAllAnswers() != nil ||
		parser.SkipAllAuthorities() != nil || parser.SkipAllAdditionals() != nil {
		return false
	}
	return true
}

func replayableDNSQuery(query []byte) bool {
	if len(query) < 12 || query[2]&0xf8 != 0 || query[4] != 0 || query[5] > 1 {
		return false
	}
	if query[5] == 0 {
		return true
	}
	_, qtype, _, ok := questionIdentity(query)
	return ok && qtype != dns.TypeIXFR && qtype != dns.TypeAXFR
}

func truncatedDNSReply(query, response []byte) bool {
	if !validDNSWire(query) || dnsResponsePacket(query) || len(response) < 12 || len(response) > maxDNSMessage ||
		response[2]&0x82 != 0x82 || query[2]&0x78 != response[2]&0x78 || !bytes.Equal(query[:2], response[:2]) {
		return false
	}
	questions := binary.BigEndian.Uint16(response[4:6])
	// A header-only TC response has no question. The connected upstream
	// socket, ID and opcode still bind it to this exchange.
	if questions == 0 {
		return true
	}
	if questions != 1 || binary.BigEndian.Uint16(query[4:6]) != 1 {
		return false
	}
	// RR sections may be incomplete when TC is set; the question may not.
	return sameQuestionFields(query, response)
}
