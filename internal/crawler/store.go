package crawler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	DB     *sql.DB
	unlock func() error
}
type Run struct {
	ID, Date, ConfigHash, InputHash string
	Complete                        bool
	Config                          Config
}

const schema = `
CREATE TABLE IF NOT EXISTS go_run (singleton INTEGER PRIMARY KEY CHECK(singleton=1), run_id TEXT, date TEXT, config_hash TEXT, input_hash TEXT, complete INTEGER NOT NULL DEFAULT 0, config_json TEXT);
CREATE TABLE IF NOT EXISTS go_domains (domain TEXT PRIMARY KEY, tld TEXT NOT NULL, complete INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS go_domains_pending ON go_domains(complete,domain);
CREATE TABLE IF NOT EXISTS go_hosts (host TEXT PRIMARY KEY, complete INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS go_hosts_pending ON go_hosts(complete,host);
CREATE TABLE IF NOT EXISTS go_ips (ip TEXT PRIMARY KEY, result_json TEXT NOT NULL DEFAULT '', complete INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS go_ips_pending ON go_ips(complete,ip);
CREATE TABLE IF NOT EXISTS job (type TEXT, domain TEXT, host TEXT, priority INTEGER, tld TEXT, UNIQUE(type,domain,host));
CREATE INDEX IF NOT EXISTS job_host ON job(host);
CREATE INDEX IF NOT EXISTS job_domain ON job(domain);
CREATE INDEX IF NOT EXISTS job_tld_type ON job(tld,type);
CREATE TABLE IF NOT EXISTS soa (host TEXT PRIMARY KEY, primaryBySOA TEXT, primaryByRank TEXT, primaryInHouse INTEGER, secondary INTEGER, total INTEGER, soa TEXT, tld TEXT);
CREATE TABLE IF NOT EXISTS ip4 (host TEXT PRIMARY KEY, ip TEXT, asn TEXT, city TEXT, region_name TEXT, country_code TEXT, longitude REAL, latitude REAL);
CREATE INDEX IF NOT EXISTS ip4_ip ON ip4(ip);
CREATE TABLE IF NOT EXISTS ip6 (host TEXT PRIMARY KEY, ip TEXT, valid, id TEXT, type TEXT);
CREATE INDEX IF NOT EXISTS ip6_ip ON ip6(ip);
CREATE TABLE IF NOT EXISTS ping (ip TEXT PRIMARY KEY, count INTEGER, min REAL, avg REAL, max REAL, mdev REAL);
CREATE TABLE IF NOT EXISTS rdns (ip TEXT PRIMARY KEY, reverse TEXT);
CREATE TABLE IF NOT EXISTS tcp (ip TEXT PRIMARY KEY, port25 TEXT, port80 TEXT, port443 TEXT, starttls TEXT);
CREATE TABLE IF NOT EXISTS tracert (ip TEXT PRIMARY KEY, mtu INTEGER, hops INTEGER, path TEXT);
INSERT OR IGNORE INTO ping VALUES ('n/a',0,NULL,NULL,NULL,NULL);
INSERT OR IGNORE INTO rdns VALUES ('n/a','n/a');
INSERT OR IGNORE INTO tcp VALUES ('n/a','n/a','n/a','n/a','n/a');
INSERT OR IGNORE INTO tracert VALUES ('n/a',NULL,NULL,'n/a');
INSERT OR IGNORE INTO ip4 VALUES ('n/a','n/a','n/a','n/a','n/a','n/a',NULL,NULL);
INSERT OR IGNORE INTO ip6 VALUES ('n/a','n/a','n/a','n/a','n/a');
PRAGMA user_version=1;
`

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	unlock, err := acquireLock(path + ".lock")
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		unlock()
		return nil, err
	}
	if err = file.Close(); err != nil {
		unlock()
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		unlock()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*Store, error) { db.Close(); unlock(); return nil, err }
	var version, count int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table'").Scan(&count); err != nil {
		return fail(err)
	}
	if version > 1 || (version == 0 && count > 0) {
		return fail(fmt.Errorf("state database is not a supported Go crawl; choose a new state_db"))
	}
	if _, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON;"); err != nil {
		return fail(err)
	}
	if _, err = db.Exec(schema); err != nil {
		return fail(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		return fail(err)
	}
	return &Store{db, unlock}, nil
}
func (s *Store) Close() error { return errors.Join(s.DB.Close(), s.unlock()) }

func (s *Store) Run(ctx context.Context) (Run, error) {
	var r Run
	var raw string
	err := s.DB.QueryRowContext(ctx, "SELECT run_id,date,config_hash,input_hash,complete,config_json FROM go_run WHERE singleton=1").Scan(&r.ID, &r.Date, &r.ConfigHash, &r.InputHash, &r.Complete, &raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &r.Config)
	}
	return r, err
}

func (s *Store) Prepare(ctx context.Context, c Config) (Run, error) {
	files, err := inputFiles(c.InputDir)
	if err != nil {
		return Run{}, err
	}
	resources := append([]string{}, files...)
	resources = append(resources, c.Blacklist)
	if c.Has("ip6Type") {
		resources = append(resources, c.PrefixFile)
	}
	if c.Has("geoip") {
		resources = append(resources, c.CityDB, c.ASNDB)
	}
	inputHash, err := fingerprintFiles(resources)
	if err != nil {
		return Run{}, err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return Run{}, err
	}
	sum := sha256.Sum256(raw)
	configHash := hex.EncodeToString(sum[:])
	existing, err := s.Run(ctx)
	if err == nil {
		if existing.ConfigHash != configHash || existing.InputHash != inputHash {
			return Run{}, fmt.Errorf("configuration or input changed since this crawl began; restore it or use a new state_db")
		}
		return existing, nil
	}
	if err != sql.ErrNoRows {
		return Run{}, err
	}
	blocked := map[string]bool{}
	if c.Blacklist != "" {
		if err = scanDomains(c.Blacklist, func(d string) error { blocked[d] = true; return nil }); err != nil {
			return Run{}, err
		}
	}
	now := time.Now().UTC()
	r := Run{ID: now.Format("2006-01-02__15-04-05.000000000"), Date: now.Format("2006-01-02"), ConfigHash: configHash, InputHash: inputHash, Config: c}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO go_domains(domain,tld) VALUES (?,?)")
	if err != nil {
		return Run{}, err
	}
	defer stmt.Close()
	for _, file := range files {
		if err = scanDomains(file, func(d string) error {
			if blocked[d] {
				return nil
			}
			parts := strings.Split(d, ".")
			_, e := stmt.ExecContext(ctx, d, parts[len(parts)-1])
			return e
		}); err != nil {
			return Run{}, err
		}
	}
	var n int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM go_domains").Scan(&n); err != nil {
		return Run{}, err
	}
	if n == 0 {
		return Run{}, fmt.Errorf("no domains remain after filtering")
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO go_run(singleton,run_id,date,config_hash,input_hash,config_json) VALUES (1,?,?,?,?,?)", r.ID, r.Date, r.ConfigHash, r.InputHash, string(raw)); err != nil {
		return Run{}, err
	}
	return r, tx.Commit()
}

func (s *Store) pending(ctx context.Context, query string, limit int) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var item string
		if err = rows.Scan(&item); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
func (s *Store) PendingDomains(ctx context.Context, n int) ([]string, error) {
	return s.pending(ctx, "SELECT domain FROM go_domains WHERE complete=0 ORDER BY domain LIMIT ?", n)
}
func (s *Store) PendingHosts(ctx context.Context, n int) ([]string, error) {
	return s.pending(ctx, "SELECT host FROM go_hosts WHERE complete=0 ORDER BY host LIMIT ?", n)
}
func (s *Store) PendingIPs(ctx context.Context, n int) ([]string, error) {
	return s.pending(ctx, "SELECT ip FROM go_ips WHERE complete=0 ORDER BY ip LIMIT ?", n)
}

func (s *Store) QueueHosts(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, "INSERT OR IGNORE INTO go_hosts(host) SELECT DISTINCT host FROM job WHERE host!='n/a'")
	return err
}
func (s *Store) QueueIPs(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, "INSERT OR IGNORE INTO go_ips(ip) SELECT ip FROM ip4 WHERE ip!='n/a' UNION SELECT ip FROM ip6 WHERE ip!='n/a'")
	return err
}

func (s *Store) SaveDomain(ctx context.Context, r DomainResult) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM job WHERE domain=?", r.Domain); err != nil {
		return err
	}
	for _, j := range r.Jobs {
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO job VALUES (?,?,?,?,?)", j.Type, j.Domain, j.Host, j.Priority, j.TLD); err != nil {
			return err
		}
	}
	if r.SOA != nil {
		a := r.SOA
		if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO soa VALUES (?,?,?,?,?,?,?,?)", a.Host, a.Primary, a.Rank, a.InHouse, a.Secondary, a.Total, a.Record, a.TLD); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE go_domains SET complete=1 WHERE domain=?", r.Domain); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) SaveAddresses(ctx context.Context, r AddressResult) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO ip4 VALUES (?,?, 'n/a','n/a','n/a','n/a',NULL,NULL)", r.Host, text(r.IPv4)); err != nil {
		return err
	}
	valid := any(NA)
	if r.IPv6 != "" {
		valid = boolean(r.IPv6Valid)
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO ip6 VALUES (?,?,?,?,?)", r.Host, text(r.IPv6), valid, text(r.IPv6ID), text(r.IPv6Type)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO go_hosts(host,complete) VALUES (?,1) ON CONFLICT(host) DO UPDATE SET complete=1", r.Host); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) SaveMeasurement(ctx context.Context, r Measurement) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statements := []struct {
		q    string
		args []any
	}{
		{"INSERT OR REPLACE INTO ping VALUES (?,?,?,?,?,?)", []any{r.IP, r.Ping.Count, r.Ping.Min, r.Ping.Avg, r.Ping.Max, r.Ping.Jitter}},
		{"INSERT OR REPLACE INTO rdns VALUES (?,?)", []any{r.IP, text(r.Reverse)}},
		{"INSERT OR REPLACE INTO tcp VALUES (?,?,?,?,?)", []any{r.IP, boolean(r.Port25), boolean(r.Port80), boolean(r.Port443), boolean(r.StartTLS)}},
		{"INSERT OR REPLACE INTO tracert VALUES (?,?,?,?)", []any{r.IP, r.Trace.MTU, r.Trace.Hops, text(r.Trace.Path)}},
		{"UPDATE ip4 SET asn=?,city=?,region_name=?,country_code=?,longitude=?,latitude=? WHERE ip=?", []any{text(r.Geo.ASN), text(r.Geo.City), text(r.Geo.Region), text(r.Geo.Country), r.Geo.Longitude, r.Geo.Latitude, r.IP}},
		{"INSERT OR REPLACE INTO go_ips(ip,result_json,complete) VALUES (?,?,1)", []any{r.IP, string(raw)}},
	}
	for _, st := range statements {
		if _, err = tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) Ready(ctx context.Context) error {
	for i, get := range []func(context.Context, int) ([]string, error){s.PendingDomains, s.PendingHosts, s.PendingIPs} {
		if i == 1 {
			if err := s.QueueHosts(ctx); err != nil {
				return err
			}
		}
		if i == 2 {
			if err := s.QueueIPs(ctx); err != nil {
				return err
			}
		}
		items, err := get(ctx, 1)
		if err != nil {
			return err
		}
		if len(items) > 0 {
			return fmt.Errorf("crawl has incomplete stages; run the crawler before exporting")
		}
	}
	return nil
}
