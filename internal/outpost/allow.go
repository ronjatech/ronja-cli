package outpost

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Reach is the machine's own list, in the shape the server's report reads
// (backend/resource/routpost/reach.go): every private address, or ranges with
// ports and protocol plus DNS suffixes.
type Reach struct {
	All    bool     `json:"all,omitempty"`
	Ranges []Range  `json:"ranges,omitempty"`
	DNS    []string `json:"dns,omitempty"`
}

// Range is one address range, its ports (every port when empty) and protocol.
type Range struct {
	CIDR     string `json:"cidr"`
	Ports    []int  `json:"ports,omitempty"`
	Protocol string `json:"protocol,omitempty"`
}

// The server's bounds on a list (routpost.maxRanges, maxPortsPerRng, maxDNS).
const (
	maxRanges   = 100
	maxPorts    = 64
	maxSuffixes = 50
)

// privateRanges is what a list may name: RFC 1918 and the shared address
// space, as the server's list does. innerNet is the tunnel's inner network,
// outside every private range so no list covers it; the outpost is innerAddr
// in it. backend/resource/routpost and backend/platform/netjoin hold the same
// values, and a backend test compares them with this block.
//
// BEGIN outpost-ranges
var (
	privateRanges = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("100.64.0.0/10"),
	}
	innerNet  = netip.MustParsePrefix("198.19.0.0/16")
	innerAddr = netip.MustParseAddr("198.19.0.1")
)

// END outpost-ranges

// ErrNoList is install's refusal when neither list option is given.
var ErrNoList = errors.New("say what this outpost may reach: --allow <range>:<ports>[/udp] (once per range), or --allow-all for every private address, leaving the choice to the list in Ronja")

// ParseReach builds the machine's list from install's options. Each allow and
// dns value may hold several entries separated by spaces or semicolons, which
// is how the MSI passes its one ALLOW and DNS property.
func ParseReach(allow []string, allowAll bool, dns []string) (Reach, error) {
	var entries, suffixes []string
	for _, a := range allow {
		entries = append(entries, splitList(a)...)
	}
	for _, d := range dns {
		suffixes = append(suffixes, splitList(strings.ReplaceAll(d, ",", " "))...)
	}
	switch {
	case allowAll && len(entries) > 0:
		return Reach{}, errors.New("--allow-all already allows every private address; give --allow ranges or --allow-all, not both")
	case allowAll:
		if len(suffixes) > 0 {
			return Reach{}, errors.New("--allow-all already answers every name the list in Ronja allows; --dns goes with --allow ranges")
		}
		return Reach{All: true}, nil
	case len(entries) == 0:
		return Reach{}, ErrNoList
	}
	if len(entries) > maxRanges {
		return Reach{}, fmt.Errorf("--allow: at most %d ranges", maxRanges)
	}
	if len(suffixes) > maxSuffixes {
		return Reach{}, fmt.Errorf("--dns: at most %d suffixes", maxSuffixes)
	}
	var out Reach
	for _, e := range entries {
		rg, err := parseRange(e)
		if err != nil {
			return Reach{}, err
		}
		out.Ranges = append(out.Ranges, rg)
	}
	for _, s := range suffixes {
		s = strings.Trim(strings.ToLower(s), ".")
		if s == "" || !validSuffix(s) {
			return Reach{}, fmt.Errorf("--dns: %q is not a DNS suffix such as factory.local", s)
		}
		if !slices.Contains(out.DNS, s) {
			out.DNS = append(out.DNS, s)
		}
	}
	return out, nil
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ';' || r == '\t' || r == '\n' || r == '\r' })
}

// parseRange reads <range>[:<ports>][/udp]: 10.20.0.0/24:1433,445,
// 10.20.0.14:161/udp, or 10.20.0.0/24 for every TCP port. A port list may
// hold ranges written 8000-8010.
func parseRange(entry string) (Range, error) {
	addr, rest, hasPorts := strings.Cut(entry, ":")
	proto := "tcp"
	if hasPorts {
		if p, ok := strings.CutSuffix(rest, "/udp"); ok {
			rest, proto = p, "udp"
		} else if p, ok := strings.CutSuffix(rest, "/tcp"); ok {
			rest = p
		}
	}
	var p netip.Prefix
	var err error
	if strings.Contains(addr, "/") {
		p, err = netip.ParsePrefix(addr)
	} else {
		var a netip.Addr
		if a, err = netip.ParseAddr(addr); err == nil {
			p = netip.PrefixFrom(a, a.BitLen())
		}
	}
	if err != nil || !p.Addr().Is4() {
		return Range{}, fmt.Errorf("--allow %s: %q is not an IPv4 range such as 10.20.0.0/24 or an address such as 10.20.0.14", entry, addr)
	}
	p = p.Masked()
	if !isPrivate(p) {
		return Range{}, fmt.Errorf("--allow %s: %s is not a private range; an outpost reaches only 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 and 100.64.0.0/10", entry, p)
	}
	rg := Range{CIDR: p.String(), Protocol: proto}
	if !hasPorts || rest == "*" {
		return rg, nil
	}
	for _, part := range strings.Split(rest, ",") {
		lo, hi, isSpan := strings.Cut(part, "-")
		from, err1 := strconv.Atoi(strings.TrimSpace(lo))
		to := from
		var err2 error
		if isSpan {
			to, err2 = strconv.Atoi(strings.TrimSpace(hi))
		}
		if err1 != nil || err2 != nil || from < 1 || to > 65535 || from > to {
			return Range{}, fmt.Errorf("--allow %s: %q is not a port between 1 and 65535 or a span such as 8000-8010", entry, part)
		}
		for port := from; port <= to; port++ {
			if !slices.Contains(rg.Ports, port) {
				rg.Ports = append(rg.Ports, port)
			}
			if len(rg.Ports) > maxPorts {
				return Range{}, fmt.Errorf("--allow %s: at most %d ports per range; leave the ports out to allow every port", entry, maxPorts)
			}
		}
	}
	slices.Sort(rg.Ports)
	return rg, nil
}

func isPrivate(p netip.Prefix) bool {
	for _, priv := range privateRanges {
		if priv.Bits() <= p.Bits() && priv.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

func validSuffix(s string) bool {
	if len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// Describe is the list as status prints it, one line per entry.
func (r Reach) Describe() []string {
	if r.All {
		return []string{"every private address (the list in Ronja decides)"}
	}
	var lines []string
	for _, rg := range r.Ranges {
		ports := "every port"
		if len(rg.Ports) > 0 {
			ps := make([]string, len(rg.Ports))
			for i, p := range rg.Ports {
				ps[i] = strconv.Itoa(p)
			}
			ports = "port " + strings.Join(ps, ", ")
		}
		lines = append(lines, fmt.Sprintf("%s %s %s", rg.CIDR, rg.Protocol, ports))
	}
	for _, s := range r.DNS {
		lines = append(lines, "names under "+s)
	}
	return lines
}
