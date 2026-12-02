package crawler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	probing "github.com/prometheus-community/pro-bing"
)

type fixtureResolver struct {
	records map[string][]dns.RR
	fail    map[string]error
	calls   atomic.Int64
}

func key(name string, kind uint16) string {
	return strings.TrimSuffix(name, ".") + "/" + dns.TypeToString[kind]
}
func (f *fixtureResolver) Lookup(ctx context.Context, name string, kind uint16) ([]dns.RR, error) {
	f.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.records[key(name, kind)], f.fail[key(name, kind)]
}

type fixtureMeasurer struct {
	calls atomic.Int64
	fail  error
}

func (m *fixtureMeasurer) Measure(ctx context.Context, ip string) (Measurement, error) {
	m.calls.Add(1)
	if m.fail != nil {
		return Measurement{}, m.fail
	}
	avg := 10.0
	maximum := 15.0
	hops := 10
	if strings.Contains(ip, ":") {
		avg = 20
		maximum = 30
		hops = 5
	}
	return Measurement{IP: ip, Reverse: "fixture", Geo: Geo{Country: "GB", Longitude: number(0), Latitude: number(51.5)}, Ping: Ping{Count: 5, Min: number(1), Avg: number(avg), Max: number(maximum), Jitter: number(2)}, Trace: Trace{Hops: integer(hops), Path: ip}, Port80: true, Port443: true, Port25: true, StartTLS: true}, ctx.Err()
}

func fixture(t *testing.T) (Config, *Store, Run, *fixtureResolver, *fixtureMeasurer) {
	t.Helper()
	root := t.TempDir()
	c := Defaults()
	c.InputDir = filepath.Join(root, "domains")
	c.OutputDir = filepath.Join(root, "crawls")
	c.StateDB = filepath.Join(root, "state.db")
	c.Blacklist = ""
	c.Metrics = []string{"soa", "reverse", "ping", "path", "tcp80", "tcp443", "tcp25", "tls"}
	c.WWWPrefixes = []string{"www"}
	c.NTPPrefixes = []string{"ntp"}
	c.BatchSize = 2
	c.Workers = 2
	if err := os.Mkdir(c.InputDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.InputDir, "a.txt"), []byte("A.COM\na.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.InputDir, "b.txt"), []byte("b.uk\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(c.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	run, err := s.Prepare(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	r := &fixtureResolver{records: map[string][]dns.RR{}, fail: map[string]error{}}
	for _, domain := range []string{"a.com", "b.uk"} {
		r.records[key(domain, dns.TypeNS)] = []dns.RR{&dns.NS{Ns: "shared.example."}}
		r.records[key(domain, dns.TypeMX)] = []dns.RR{&dns.MX{Preference: 10, Mx: "shared.example."}}
		r.records[key(domain, dns.TypeSOA)] = []dns.RR{&dns.SOA{Ns: "shared.example.", Mbox: "hostmaster.example.", Serial: 1}}
	}
	for _, host := range []string{"shared.example", "www.a.com", "www.b.uk", "ntp.a.com", "ntp.b.uk"} {
		r.records[key(host, dns.TypeA)] = []dns.RR{&dns.A{A: net.ParseIP("192.0.2.1")}}
		r.records[key(host, dns.TypeAAAA)] = []dns.RR{&dns.AAAA{AAAA: net.ParseIP("2001:db8::1")}}
	}
	return c, s, run, r, &fixtureMeasurer{}
}
func collect(t *testing.T, c Config, s *Store, r Resolver, m Measurer) error {
	t.Helper()
	runner := Runner{Store: s, Config: c, Discovery: &Discovery{Config: c, Resolver: r}, Measurer: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return runner.Collect(context.Background())
}
func scalar(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func readCSV(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestCompleteCrawlAndResume(t *testing.T) {
	c, s, run, resolver, measurer := fixture(t)
	if err := collect(t, c, s, resolver, measurer); err != nil {
		t.Fatal(err)
	}
	if measurer.calls.Load() != 2 {
		t.Fatalf("shared addresses measured %d times", measurer.calls.Load())
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM go_domains") != 2 {
		t.Fatal("domain deduplication failed")
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM job") != 8 {
		t.Fatal("missing feature jobs")
	}
	calls := resolver.calls.Load()
	if err := collect(t, c, s, resolver, measurer); err != nil {
		t.Fatal(err)
	}
	if resolver.calls.Load() != calls || measurer.calls.Load() != 2 {
		t.Fatal("completed stages were repeated")
	}
	next, err := s.Prepare(context.Background(), c)
	if err != nil || next.ID != run.ID {
		t.Fatalf("run identity changed: %v", err)
	}
	if err = Export(context.Background(), s, run, c.OutputDir, nil, "test"); err != nil {
		t.Fatal(err)
	}
	for _, tld := range []string{"com", "uk"} {
		dir := filepath.Join(c.OutputDir, tld, run.ID)
		rows := readCSV(t, filepath.Join(dir, "ping_WWW_"+tld+".log"))
		if len(rows) != 1 || rows[0][12] != "30" {
			t.Fatalf("IPv6 maximum corrupted: %v", rows)
		}
		geo := readCSV(t, filepath.Join(dir, "path_WWW_"+tld+".log"))
		if geo[0][5] != NA {
			t.Fatal("invented path MTU")
		}
		var manifest Manifest
		raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw, &manifest); err != nil || manifest.RunID != run.ID {
			t.Fatal("invalid provenance manifest")
		}
	}
	if err = Export(context.Background(), s, run, c.OutputDir, nil, "test"); err != nil {
		t.Fatal("repeat export:", err)
	}
}

func TestDNSFailureDoesNotMarkDomainComplete(t *testing.T) {
	c, s, _, resolver, m := fixture(t)
	resolver.fail[key("a.com", dns.TypeMX)] = errors.New("temporary resolver failure")
	if err := collect(t, c, s, resolver, m); err == nil {
		t.Fatal("resolver error swallowed")
	}
	if scalar(t, s.DB, "SELECT complete FROM go_domains WHERE domain='a.com'") != 0 {
		t.Fatal("failed domain checkpointed")
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM job WHERE domain='a.com'") != 0 {
		t.Fatal("partial domain jobs committed")
	}
	delete(resolver.fail, key("a.com", dns.TypeMX))
	if err := collect(t, c, s, resolver, m); err != nil {
		t.Fatal(err)
	}
}

func TestIPFailureCanResumeWithoutRepeatingDNS(t *testing.T) {
	c, s, _, r, m := fixture(t)
	m.fail = errors.New("probe unavailable")
	if err := collect(t, c, s, r, m); err == nil {
		t.Fatal("measurement error swallowed")
	}
	calls := r.calls.Load()
	if scalar(t, s.DB, "SELECT COUNT(*) FROM go_ips WHERE complete=1") != 0 {
		t.Fatal("failed probe checkpointed")
	}
	m.fail = nil
	if err := collect(t, c, s, r, m); err != nil {
		t.Fatal(err)
	}
	if r.calls.Load() != calls {
		t.Fatal("DNS repeated during IP resume")
	}
}

func TestResumeRejectsChangedInputOrConfiguration(t *testing.T) {
	c, s, _, _, _ := fixture(t)
	changed := c
	changed.PingCount++
	if _, err := s.Prepare(context.Background(), changed); err == nil {
		t.Fatal("configuration change accepted")
	}
	if err := os.WriteFile(filepath.Join(c.InputDir, "b.txt"), []byte("changed.uk\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prepare(context.Background(), c); err == nil {
		t.Fatal("input change accepted")
	}
}

func TestAtomicStageWrites(t *testing.T) {
	_, s, _, _, _ := fixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec("CREATE TRIGGER fail_job BEFORE INSERT ON job WHEN NEW.host='fail.example' BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	err := s.SaveDomain(ctx, DomainResult{Domain: "a.com", Jobs: []Job{{"WWW", "a.com", "ok.example", "com", 0}, {"WWW", "a.com", "fail.example", "com", 0}}})
	if err == nil || scalar(t, s.DB, "SELECT COUNT(*) FROM job") != 0 || scalar(t, s.DB, "SELECT complete FROM go_domains WHERE domain='a.com'") != 0 {
		t.Fatal("domain transaction partially committed")
	}
	if _, err = s.DB.Exec("CREATE TRIGGER fail_ip6 BEFORE INSERT ON ip6 WHEN NEW.host='fixture' BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	err = s.SaveAddresses(ctx, AddressResult{Host: "fixture", IPv4: "192.0.2.1", IPv6: "2001:db8::1"})
	if err == nil || scalar(t, s.DB, "SELECT COUNT(*) FROM ip4 WHERE host='fixture'") != 0 || scalar(t, s.DB, "SELECT COUNT(*) FROM go_hosts") != 0 {
		t.Fatal("address transaction partially committed")
	}
	if _, err = s.DB.Exec("CREATE TRIGGER fail_tcp BEFORE INSERT ON tcp WHEN NEW.ip='192.0.2.1' BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	err = s.SaveMeasurement(ctx, Measurement{IP: "192.0.2.1", Ping: Ping{Avg: number(10)}})
	if err == nil || scalar(t, s.DB, "SELECT COUNT(*) FROM ping WHERE ip='192.0.2.1'") != 0 || scalar(t, s.DB, "SELECT COUNT(*) FROM go_ips") != 0 {
		t.Fatal("measurement transaction partially committed")
	}
}

func TestMissingMeasurementsAndSharedServiceSummaries(t *testing.T) {
	c, s, _, r, m := fixture(t)
	if err := collect(t, c, s, r, m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(summarySQL); err != nil {
		t.Fatal(err)
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM go_host_metrics WHERE tld='com' AND type IN ('NS','MX')") != 2 {
		t.Fatal("shared host lost a service or multiplied rows")
	}
	if _, err := s.DB.Exec("UPDATE ping SET avg=NULL WHERE ip='192.0.2.1'"); err != nil {
		t.Fatal(err)
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM go_host_metrics WHERE avg4 IS NOT NULL AND avg6 IS NOT NULL") != 0 {
		t.Fatal("failed ping counted as comparable")
	}
	var faster int
	var ratio float64
	if err := s.DB.QueryRow("SELECT faster,pingratio FROM go_domain_summary WHERE domain='a.com'").Scan(&faster, &ratio); err != nil {
		t.Fatal(err)
	}
	if faster != 0 || ratio != 0 {
		t.Fatal("failed IPv4 ping counted as IPv6 win")
	}
	var lon, lat float64
	if err := s.DB.QueryRow("SELECT longitude,latitude FROM ip4 WHERE host='www.a.com'").Scan(&lon, &lat); err != nil {
		t.Fatal(err)
	}
	if lon != 0 || lat != 51.5 {
		t.Fatal("geography coordinates corrupted")
	}
}

func TestNegativeDNSDomainsRemainInDenominator(t *testing.T) {
	c, s, run, r, m := fixture(t)
	c.Features = []string{"NS", "MX"}
	c.Metrics = nil
	r.records = map[string][]dns.RR{}
	if err := collect(t, c, s, r, m); err != nil {
		t.Fatal(err)
	}
	run.Config = c
	if err := Export(context.Background(), s, run, c.OutputDir, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM go_domain_summary") != 2 {
		t.Fatal("negative domains vanished from denominator")
	}
	if scalar(t, s.DB, "SELECT SUM(ns_hosts+mx_hosts) FROM go_domain_summary") != 0 {
		t.Fatal("absent DNS records counted as hosts")
	}
}

func TestExportRejectsIncompleteStateAndConflictingDirectory(t *testing.T) {
	c, s, run, r, m := fixture(t)
	if err := Export(context.Background(), s, run, c.OutputDir, nil, "test"); err == nil {
		t.Fatal("incomplete crawl exported")
	}
	if err := collect(t, c, s, r, m); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(c.OutputDir, "com", run.ID)
	if err := os.MkdirAll(final, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Export(context.Background(), s, run, c.OutputDir, nil, "test"); err == nil {
		t.Fatal("unverified export directory overwritten")
	}
}

func TestWorkerBoundAndCancellation(t *testing.T) {
	var active, peak atomic.Int32
	items := make([]string, 25)
	err := parallel(context.Background(), items, 3, func(ctx context.Context, _ string) error {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		return nil
	})
	if err != nil || peak.Load() > 3 || peak.Load() < 2 {
		t.Fatalf("worker bound broken: peak=%d err=%v", peak.Load(), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err = parallel(ctx, items, 3, func(ctx context.Context, _ string) error { return ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost")
	}
}

func TestDomainsAndConfiguration(t *testing.T) {
	for raw, want := range map[string]string{" EXAMPLE.COM. ": "example.com", "bücher.example": "xn--bcher-kva.example"} {
		got, err := NormalizeDomain(raw)
		if err != nil || got != want {
			t.Fatalf("%q => %q %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "127.0.0.1", "-bad.example", "bad..example", "https://example.com", "bad_name.example"} {
		if _, err := NormalizeDomain(raw); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	root := t.TempDir()
	file := filepath.Join(root, "config.json")
	if err := os.WriteFile(file, []byte(`{"workers":2,"metrics":[],"dns_servers":["::1"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if c.Workers != 2 || c.StateDB != filepath.Join(root, "ips-go.db") || c.DNSServers[0] != "[::1]:53" {
		t.Fatal("configuration defaults or paths invalid")
	}
	for _, raw := range []string{`null`, `{"dns_servers":["127.0.0.1:99999"]}`, `{"workers":0}`, `{"features":["invalid"]}`, `{"unknown":true}`, `{} {}`, `{"metrics":["tls"]}`} {
		if err = os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = LoadConfig(file); err == nil {
			t.Fatalf("accepted invalid config %s", raw)
		}
	}
}

func TestPrefixLongestMatchAndSOABoundary(t *testing.T) {
	file := filepath.Join(t.TempDir(), "prefixes")
	if err := os.WriteFile(file, []byte("U1,tag,name,GB,2001:db8::/32\nU2,tag,name,GB,2001:db8:1::/48\n"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := LoadPrefixes(file)
	if err != nil {
		t.Fatal(err)
	}
	id, kind := db.Classify(netip.MustParseAddr("2001:db8:1::1"))
	if id != "U2" || kind != "undefined" {
		t.Fatal("longest prefix not selected")
	}
	c := Defaults()
	c.Features = []string{"NS"}
	c.Metrics = []string{"soa"}
	r := &fixtureResolver{records: map[string][]dns.RR{key("example.com", dns.TypeNS): {&dns.NS{Ns: "badexample.com."}}, key("example.com", dns.TypeSOA): {&dns.SOA{Ns: "ns.example.com.", Mbox: "hostmaster.example.com."}}}}
	got, err := (&Discovery{Config: c, Resolver: r}).Discover(context.Background(), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.SOA == nil || got.SOA.InHouse != 0 {
		t.Fatal("unrelated suffix counted as in-house nameserver")
	}
}

func TestPingAndTraceStatistics(t *testing.T) {
	stats := pingStatistics(&probing.Statistics{PacketsSent: 5})
	if stats.Avg != nil || stats.Max != nil {
		t.Fatal("packet loss converted to zero latency")
	}
	stats = pingStatistics(&probing.Statistics{PacketsSent: 3, PacketsRecv: 3, MinRtt: 10 * time.Millisecond, AvgRtt: 20 * time.Millisecond, MaxRtt: 30 * time.Millisecond, Rtts: []time.Duration{10 * time.Millisecond, 30 * time.Millisecond, 20 * time.Millisecond}})
	if *stats.Max != 30 || *stats.Jitter != 15 {
		t.Fatal("ping maximum or jitter invalid")
	}
	c := Defaults()
	c.Metrics = nil
	c.MaxTTL = 2
	var commands bytes.Buffer
	trace, err := traceProtocol(context.Background(), &commands, strings.NewReader("1 ttl-expired ip-4 192.0.2.1\n2 reply ip-4 192.0.2.2\n"), netip.MustParseAddr("192.0.2.2"), c, nil)
	if err != nil || trace.Hops == nil || *trace.Hops != 2 || trace.MTU != nil {
		t.Fatalf("trace: %+v %v", trace, err)
	}
	if !strings.Contains(commands.String(), "ttl 2") {
		t.Fatal("max_ttl was excluded")
	}
	_, err = traceProtocol(context.Background(), io.Discard, strings.NewReader("1 permission-denied\n"), netip.MustParseAddr("192.0.2.2"), c, nil)
	if err == nil {
		t.Fatal("helper failure swallowed")
	}
}

func TestCSVQuoting(t *testing.T) {
	_, s, _, _, _ := fixture(t)
	file := filepath.Join(t.TempDir(), "fixture.csv")
	if err := csvQuery(context.Background(), s.DB, file, "SELECT ?,?,NULL", "a,b", "a\"b\nsecond line"); err != nil {
		t.Fatal(err)
	}
	got := readCSV(t, file)
	want := [][]string{{"a,b", "a\"b\nsecond line", NA}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CSV roundtrip mismatch: %v", got)
	}
}

func TestLegacyStateIsNotModified(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE job(domain)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if store, err := OpenStore(path); err == nil {
		store.Close()
		t.Fatal("legacy state silently adopted")
	}
}

func TestConcurrentCheckpointWrites(t *testing.T) {
	_, s, _, _, _ := fixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.SaveMeasurement(context.Background(), Measurement{IP: "192.0.2.1", Ping: Ping{Avg: number(10)}})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if scalar(t, s.DB, "SELECT COUNT(*) FROM go_ips") != 1 {
		t.Fatal("duplicate IP checkpoints")
	}
}
