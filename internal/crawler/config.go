package crawler

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type Config struct {
	InputDir           string   `json:"input_dir"`
	OutputDir          string   `json:"output_dir"`
	StateDB            string   `json:"state_db"`
	Blacklist          string   `json:"blacklist"`
	PrefixFile         string   `json:"prefix_file"`
	CityDB             string   `json:"city_db"`
	ASNDB              string   `json:"asn_db"`
	Features           []string `json:"features"`
	Metrics            []string `json:"metrics"`
	WWWPrefixes        []string `json:"www_prefixes"`
	NTPPrefixes        []string `json:"ntp_prefixes"`
	DNSServers         []string `json:"dns_servers"`
	Workers            int      `json:"workers"`
	BatchSize          int      `json:"batch_size"`
	TimeoutSeconds     int      `json:"timeout_seconds"`
	DNSTimeoutSeconds  int      `json:"dns_timeout_seconds"`
	DNSAttempts        int      `json:"dns_attempts"`
	SMTPTimeoutSeconds int      `json:"smtp_timeout_seconds"`
	PingCount          int      `json:"ping_count"`
	PingIntervalMS     int      `json:"ping_interval_ms"`
	MaxTTL             int      `json:"max_ttl"`
	LocalIPv4          string   `json:"local_ipv4"`
	LocalIPv6          string   `json:"local_ipv6"`
	MTRPacket          string   `json:"mtr_packet"`
	MySQLDSNEnv        string   `json:"mysql_dsn_env"`
}

func Defaults() Config {
	return Config{InputDir: "domains", OutputDir: "crawls", StateDB: "ips-go.db", Blacklist: "blacklist", PrefixFile: "v6prefix.conf",
		Features: []string{"NS", "MX", "WWW", "NTP"}, Metrics: []string{"reverse", "tcp80", "tcp443", "tcp25", "tls", "ip6Type"},
		WWWPrefixes: []string{"www", "www6", "ipv6", "www.ipv6", "six"}, NTPPrefixes: []string{"ntp", "time"},
		Workers: 32, BatchSize: 1000, TimeoutSeconds: 2, DNSTimeoutSeconds: 5, DNSAttempts: 3, SMTPTimeoutSeconds: 10, PingCount: 5, PingIntervalMS: 200, MaxTTL: 30, MTRPacket: "mtr-packet"}
}

func LoadConfig(path string) (Config, error) {
	c := Defaults()
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	pointer := &c
	if err = dec.Decode(&pointer); err != nil {
		return c, fmt.Errorf("configuration: %w", err)
	}
	if pointer == nil {
		return c, fmt.Errorf("configuration must be a JSON object")
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return c, fmt.Errorf("configuration must contain exactly one JSON object")
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	for _, p := range []*string{&c.InputDir, &c.OutputDir, &c.StateDB, &c.Blacklist, &c.PrefixFile, &c.CityDB, &c.ASNDB} {
		if *p == "" {
			continue
		}
		if strings.HasPrefix(*p, "~/") {
			home, e := os.UserHomeDir()
			if e != nil {
				return c, e
			}
			*p = filepath.Join(home, (*p)[2:])
		}
		if !filepath.IsAbs(*p) {
			*p = filepath.Join(base, *p)
		}
	}
	return c, c.Validate()
}

func (c Config) Has(metric string) bool { return slices.Contains(c.Metrics, metric) }
func (c Config) Validate() error {
	if c.InputDir == "" || c.OutputDir == "" || c.StateDB == "" {
		return fmt.Errorf("input_dir, output_dir and state_db are required")
	}
	for name, n := range map[string]int{"workers": c.Workers, "batch_size": c.BatchSize, "timeout_seconds": c.TimeoutSeconds, "dns_timeout_seconds": c.DNSTimeoutSeconds, "dns_attempts": c.DNSAttempts, "smtp_timeout_seconds": c.SMTPTimeoutSeconds, "ping_count": c.PingCount, "ping_interval_ms": c.PingIntervalMS, "max_ttl": c.MaxTTL} {
		if n < 1 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if c.Workers > 4096 || c.BatchSize > 100000 || c.MaxTTL > 255 || c.DNSAttempts > 10 {
		return fmt.Errorf("workers, batch_size, max_ttl or dns_attempts exceeds its limit")
	}
	if c.TimeoutSeconds > 3600 || c.DNSTimeoutSeconds > 3600 || c.SMTPTimeoutSeconds > 3600 || c.PingCount > 1000 || c.PingIntervalMS > 60000 {
		return fmt.Errorf("measurement timeout, ping_count or ping_interval_ms exceeds its limit")
	}
	if len(c.Features) == 0 {
		return fmt.Errorf("at least one feature is required")
	}
	for _, group := range []struct{ values, allowed []string }{{c.Features, []string{"NS", "MX", "WWW", "NTP"}}, {c.Metrics, []string{"soa", "reverse", "geoip", "ping", "tcp80", "tcp443", "tcp25", "tls", "path", "ip6Type"}}} {
		seen := map[string]bool{}
		for _, v := range group.values {
			if !slices.Contains(group.allowed, v) || seen[v] {
				return fmt.Errorf("unknown or duplicate feature/metric %q", v)
			}
			seen[v] = true
		}
	}
	for _, prefixes := range [][]string{c.WWWPrefixes, c.NTPPrefixes} {
		if len(prefixes) == 0 {
			return fmt.Errorf("prefix lists cannot be empty")
		}
		for _, p := range prefixes {
			if _, err := NormalizeDomain(p + ".example"); err != nil {
				return fmt.Errorf("invalid hostname prefix %q", p)
			}
		}
	}
	for i, server := range c.DNSServers {
		host, port, err := net.SplitHostPort(server)
		if err != nil {
			if ip, err := netip.ParseAddr(server); err == nil {
				c.DNSServers[i] = net.JoinHostPort(ip.String(), "53")
			} else {
				return fmt.Errorf("DNS server must be an IP address or address:port: %q", server)
			}
		} else {
			if _, err := netip.ParseAddr(host); err != nil {
				return fmt.Errorf("DNS server must be an IP address: %q", server)
			}
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return fmt.Errorf("invalid DNS port: %q", server)
			}
		}
	}
	for _, item := range []struct {
		value string
		v6    bool
	}{{c.LocalIPv4, false}, {c.LocalIPv6, true}} {
		if item.value != "" {
			a, err := netip.ParseAddr(item.value)
			if err != nil || a.Is6() != item.v6 {
				return fmt.Errorf("invalid traceroute source address %q", item.value)
			}
		}
	}
	if c.Has("geoip") && (c.CityDB == "" || c.ASNDB == "") {
		return fmt.Errorf("geoip requires city_db and asn_db")
	}
	if c.Has("ip6Type") && c.PrefixFile == "" {
		return fmt.Errorf("ip6Type requires prefix_file")
	}
	if c.Has("tls") && !c.Has("tcp25") {
		return fmt.Errorf("tls requires tcp25")
	}
	for i, r := range c.MySQLDSNEnv {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || i > 0 && r >= '0' && r <= '9') {
			return fmt.Errorf("mysql_dsn_env must be an environment variable name, not a DSN")
		}
	}
	return nil
}
