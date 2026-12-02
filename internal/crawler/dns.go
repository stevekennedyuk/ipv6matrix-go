package crawler

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
)

type Resolver interface {
	Lookup(context.Context, string, uint16) ([]dns.RR, error)
}
type DNSResolver struct {
	Servers  []string
	Timeout  time.Duration
	Attempts int
}

func NewResolver(c Config) (*DNSResolver, error) {
	servers := append([]string{}, c.DNSServers...)
	if len(servers) == 0 {
		system, err := dns.ClientConfigFromFile("/etc/resolv.conf")
		if err != nil {
			return nil, err
		}
		for _, s := range system.Servers {
			servers = append(servers, net.JoinHostPort(s, system.Port))
		}
	}
	for i, s := range servers {
		if _, _, err := net.SplitHostPort(s); err != nil {
			servers[i] = net.JoinHostPort(s, "53")
		}
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("no DNS resolvers configured")
	}
	return &DNSResolver{servers, time.Duration(c.DNSTimeoutSeconds) * time.Second, c.DNSAttempts}, nil
}

func (r *DNSResolver) Lookup(ctx context.Context, name string, kind uint16) ([]dns.RR, error) {
	return r.lookup(ctx, dns.Fqdn(name), kind, 0)
}
func (r *DNSResolver) lookup(ctx context.Context, name string, kind uint16, depth int) ([]dns.RR, error) {
	if depth > 8 {
		return nil, fmt.Errorf("DNS alias chain exceeds 8 for %s", name)
	}
	var last error
	for attempt := 0; attempt < r.Attempts; attempt++ {
		for _, server := range r.Servers {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			q := new(dns.Msg)
			q.SetQuestion(name, kind)
			call, cancel := context.WithTimeout(ctx, r.Timeout)
			answer, _, err := (&dns.Client{Net: "udp", Timeout: r.Timeout}).ExchangeContext(call, q, server)
			if err == nil && answer.Truncated {
				answer, _, err = (&dns.Client{Net: "tcp", Timeout: r.Timeout}).ExchangeContext(call, q, server)
			}
			cancel()
			if err != nil {
				last = err
				continue
			}
			if answer.Rcode == dns.RcodeNameError {
				return nil, nil
			}
			if answer.Rcode != dns.RcodeSuccess {
				last = fmt.Errorf("DNS %s from %s for %s", dns.RcodeToString[answer.Rcode], server, name)
				continue
			}
			var records []dns.RR
			alias := ""
			for _, rr := range answer.Answer {
				if rr.Header().Rrtype == kind {
					records = append(records, rr)
				}
				if a, ok := rr.(*dns.CNAME); ok {
					alias = a.Target
				}
			}
			if len(records) == 0 && alias != "" && kind != dns.TypeCNAME {
				return r.lookup(ctx, alias, kind, depth+1)
			}
			return records, nil
		}
	}
	return nil, fmt.Errorf("DNS lookup %s %s failed: %w", name, dns.TypeToString[kind], last)
}

type Discovery struct {
	Config   Config
	Resolver Resolver
	Prefixes *PrefixDB
}

func (d *Discovery) Discover(ctx context.Context, domain string) (DomainResult, error) {
	result := DomainResult{Domain: domain}
	parts := strings.Split(domain, ".")
	tld := parts[len(parts)-1]
	add := func(kind, host string, priority int) {
		result.Jobs = append(result.Jobs, Job{kind, domain, strings.TrimSuffix(strings.ToLower(host), "."), tld, priority})
	}
	for _, kind := range d.Config.Features {
		switch kind {
		case "WWW", "NTP":
			prefixes := d.Config.WWWPrefixes
			if kind == "NTP" {
				prefixes = d.Config.NTPPrefixes
			}
			for _, p := range prefixes {
				add(kind, p+"."+domain, 0)
			}
		case "MX":
			records, err := d.Resolver.Lookup(ctx, domain, dns.TypeMX)
			if err != nil {
				return result, err
			}
			var mx []*dns.MX
			for _, rr := range records {
				if record, ok := rr.(*dns.MX); ok {
					mx = append(mx, record)
				}
			}
			slices.SortStableFunc(mx, func(a, b *dns.MX) int { return int(a.Preference) - int(b.Preference) })
			if len(mx) == 0 {
				add(kind, NA, 10)
			}
			for _, rr := range mx {
				host := rr.Mx
				if host == "." {
					host = NA
				}
				add(kind, host, int(rr.Preference))
			}
		case "NS":
			records, err := d.Resolver.Lookup(ctx, domain, dns.TypeNS)
			if err != nil {
				return result, err
			}
			var names []string
			for _, rr := range records {
				if record, ok := rr.(*dns.NS); ok {
					names = append(names, record.Ns)
					add(kind, record.Ns, len(names))
				}
			}
			if len(names) == 0 {
				add(kind, NA, 1)
			}
			if d.Config.Has("soa") {
				records, err = d.Resolver.Lookup(ctx, domain, dns.TypeSOA)
				if err != nil {
					return result, err
				}
				for _, rr := range records {
					if record, ok := rr.(*dns.SOA); ok {
						rank := NA
						inhouse := 0
						if len(names) > 0 {
							rank = names[0]
							if strings.HasSuffix(strings.TrimSuffix(rank, "."), "."+domain) || strings.TrimSuffix(rank, ".") == domain {
								inhouse = 1
							}
						}
						spare := max(0, len(names)-1)
						result.SOA = &SOA{Host: domain, TLD: tld, Primary: record.Ns, Rank: rank, InHouse: inhouse, Secondary: spare, Total: len(names), Record: fmt.Sprintf("%s,%d,%d,%d,%d,%d", record.Mbox, record.Serial, record.Refresh, record.Retry, record.Expire, record.Minttl)}
						break
					}
				}
			}
		}
	}
	return result, nil
}

func (d *Discovery) Addresses(ctx context.Context, host string) (AddressResult, error) {
	result := AddressResult{Host: host}
	for _, kind := range []uint16{dns.TypeA, dns.TypeAAAA} {
		records, err := d.Resolver.Lookup(ctx, host, kind)
		if err != nil {
			return result, err
		}
		for _, rr := range records {
			switch record := rr.(type) {
			case *dns.A:
				if kind == dns.TypeA && record.A.To4() != nil {
					result.IPv4 = record.A.String()
				}
			case *dns.AAAA:
				if kind == dns.TypeAAAA {
					ip, ok := netip.AddrFromSlice(record.AAAA)
					if ok && ip.Is6() && !ip.Is4In6() {
						result.IPv6 = ip.String()
						result.IPv6Valid = true
						if d.Prefixes != nil {
							result.IPv6ID, result.IPv6Type = d.Prefixes.Classify(ip)
						}
					}
				}
			}
			if kind == dns.TypeA && result.IPv4 != "" || kind == dns.TypeAAAA && result.IPv6 != "" {
				break
			}
		}
	}
	return result, nil
}

func reverseDNS(ctx context.Context, r Resolver, ip string) (string, error) {
	name, err := dns.ReverseAddr(ip)
	if err != nil {
		return "", err
	}
	records, err := r.Lookup(ctx, name, dns.TypePTR)
	if err != nil {
		return "", err
	}
	for _, rr := range records {
		if ptr, ok := rr.(*dns.PTR); ok {
			return strings.TrimSuffix(ptr.Ptr, "."), nil
		}
	}
	return "", nil
}
