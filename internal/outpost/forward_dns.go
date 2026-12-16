package outpost

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
)

// serveDNS answers a run's queries on innerAddr port 53 from this machine's
// resolver, for names under its pass's suffixes that the machine's list
// allows too; every other name is refused.
func (f *forwarder) serveDNS(in *gonet.UDPConn, src netip.Addr) {
	defer in.Close()
	buf := make([]byte, 4096)
	for {
		_ = in.SetReadDeadline(time.Now().Add(dnsIdle))
		n, err := in.Read(buf)
		if err != nil {
			return
		}
		p, ok := f.pass(src)
		if !ok {
			return
		}
		if resp := f.answerDNS(buf[:n], p.run, p.dns); resp != nil {
			_, _ = in.Write(resp)
		}
	}
}

func (f *forwarder) answerDNS(query []byte, run string, passDNS []string) []byte {
	var parser dnsmessage.Parser
	h, err := parser.Start(query)
	if err != nil || h.Response {
		return nil
	}
	qs, err := parser.AllQuestions()
	if err != nil {
		return nil
	}
	h.Response, h.RecursionAvailable, h.Authoritative = true, true, false
	var answers []dnsmessage.AResource
	switch {
	case len(qs) != 1:
		h.RCode = dnsmessage.RCodeFormatError
	case !underSuffix(qs[0].Name.String(), passDNS) || !f.machineAll && !underSuffix(qs[0].Name.String(), f.machineDNS):
		f.logf("refused the name %s: not under a suffix both lists name", qs[0].Name)
		h.RCode = dnsmessage.RCodeRefused
	case qs[0].Class != dnsmessage.ClassINET:
		h.RCode = dnsmessage.RCodeNotImplemented
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ips, err := f.lookup(ctx, qs[0].Name.String())
		cancel()
		var dnsErr *net.DNSError
		switch {
		case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
			h.RCode = dnsmessage.RCodeNameError
		case err != nil:
			h.RCode = dnsmessage.RCodeServerFailure
		case qs[0].Type == dnsmessage.TypeA:
			for _, ip := range ips {
				if ip = ip.Unmap(); ip.Is4() {
					answers = append(answers, dnsmessage.AResource{A: ip.As4()})
				}
			}
		}
		if f.debugf != nil {
			var got []netip.Addr
			for _, a := range answers {
				got = append(got, netip.AddrFrom4(a.A))
			}
			f.debugf("run %s: DNS %s %s → %s %v", run, qs[0].Type, qs[0].Name, h.RCode, got)
		}
	}
	b := dnsmessage.NewBuilder(nil, h)
	b.EnableCompression()
	_ = b.StartQuestions()
	for _, q := range qs {
		_ = b.Question(q)
	}
	_ = b.StartAnswers()
	for _, a := range answers {
		_ = b.AResource(dnsmessage.ResourceHeader{Name: qs[0].Name, Class: dnsmessage.ClassINET, TTL: 30}, a)
	}
	resp, err := b.Finish()
	if err != nil {
		return nil
	}
	return resp
}
