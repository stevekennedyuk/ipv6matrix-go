package crawler

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed summary.sql
var summarySQL string

type Manifest struct {
	RunID      string `json:"run_id"`
	Date       string `json:"date"`
	InputHash  string `json:"input_sha256"`
	ConfigHash string `json:"config_sha256"`
	ExportedAt string `json:"exported_at"`
	Version    string `json:"version"`
	Config     Config `json:"config"`
}

// Export regenerates only missing complete directories. MySQL publication is
// checkpointed independently, so either side can recover after a process crash.
func Export(ctx context.Context, store *Store, run Run, outputDir string, mysqlDB *sql.DB, version string) error {
	if err := store.Ready(ctx); err != nil {
		return err
	}
	if _, err := store.DB.ExecContext(ctx, summarySQL); err != nil {
		return err
	}
	if mysqlDB != nil {
		if err := validateMySQL(ctx, mysqlDB); err != nil {
			return err
		}
	}
	rows, err := store.DB.QueryContext(ctx, "SELECT DISTINCT tld FROM go_domains ORDER BY tld")
	if err != nil {
		return err
	}
	var tlds []string
	for rows.Next() {
		var tld string
		if err = rows.Scan(&tld); err != nil {
			rows.Close()
			return err
		}
		tlds = append(tlds, tld)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	for _, tld := range tlds {
		final := filepath.Join(outputDir, tld, run.ID)
		if _, err = os.Stat(final); err == nil {
			raw, e := os.ReadFile(filepath.Join(final, "manifest.json"))
			if e != nil {
				return fmt.Errorf("existing export has no valid manifest: %w", e)
			}
			var manifest Manifest
			if e = json.Unmarshal(raw, &manifest); e != nil {
				return e
			}
			if manifest.RunID != run.ID || manifest.InputHash != run.InputHash || manifest.ConfigHash != run.ConfigHash {
				return fmt.Errorf("export directory belongs to different crawl: %s", final)
			}
			if mysqlDB != nil {
				if err = exportMySQL(ctx, store.DB, mysqlDB, run, tld); err != nil {
					return err
				}
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if err = os.MkdirAll(filepath.Dir(final), 0700); err != nil {
			return err
		}
		staging, e := os.MkdirTemp(filepath.Dir(final), "."+run.ID+"-partial-")
		if e != nil {
			return e
		}
		err = exportDirectory(ctx, store.DB, run, tld, staging, version)
		if err == nil && mysqlDB != nil {
			err = exportMySQL(ctx, store.DB, mysqlDB, run, tld)
		}
		if err == nil {
			err = os.Rename(staging, final)
		}
		os.RemoveAll(staging)
		if err != nil {
			return fmt.Errorf("export %s: %w", tld, err)
		}
	}
	_, err = store.DB.ExecContext(ctx, "UPDATE go_run SET complete=1 WHERE singleton=1")
	return err
}

func exportDirectory(ctx context.Context, db *sql.DB, run Run, tld, dir, version string) error {
	for _, feature := range run.Config.Features {
		base := "SELECT '" + feature + "',domain,host,ip4,ip6"
		where := " FROM go_joined WHERE tld=? AND type=? AND (ip4!='n/a' OR ip6!='n/a') ORDER BY domain,host"
		if feature == "NS" || feature == "MX" {
			base += ",priority"
			where = " FROM go_joined WHERE tld=? AND type=? AND host!='n/a' ORDER BY domain,priority,host"
		}
		if err := csvQuery(ctx, db, filepath.Join(dir, feature+"_"+tld+".log"), base+where, tld, feature); err != nil {
			return err
		}
		metrics := map[string]string{
			"reverse": "SELECT 'reverse',domain,host,ip4,ip6,reverse4,reverse6",
			"geoip":   "SELECT 'geoip',domain,host,ip4,ip6,asn,city,region_name,country_code,longitude,latitude",
			"ip6Type": "SELECT 'ip6Type',domain,host,ip6,valid,id,ip6_type",
			"ping":    "SELECT 'ping',domain,host,ip4,ip6,ping_count,min4,avg4,max4,mdev4,min6,avg6,max6,mdev6",
			"path":    "SELECT 'path',domain,host,ip4,ip6,mtu4,hops4,hops4,path4,mtu6,hops6,hops6,path6",
		}
		for _, metric := range []string{"reverse", "geoip", "ip6Type", "ping", "path"} {
			if !run.Config.Has(metric) {
				continue
			}
			filter := where
			if metric == "ip6Type" {
				filter = " FROM go_joined WHERE tld=? AND type=? AND ip6!='n/a' ORDER BY domain,host"
			}
			if err := csvQuery(ctx, db, filepath.Join(dir, metric+"_"+feature+"_"+tld+".log"), metrics[metric]+filter, tld, feature); err != nil {
				return err
			}
		}
		for _, port := range []int{25, 80, 443} {
			if (port == 25 && feature != "MX") || (port != 25 && feature != "WWW") || !run.Config.Has(fmt.Sprintf("tcp%d", port)) {
				continue
			}
			field := map[int]string{25: "smtp", 80: "http", 443: "https"}[port]
			query := fmt.Sprintf("SELECT 'tcp%d',domain,host,'%d',ip4,ip6,%s4,%s6", port, port, field, field) + where
			if err := csvQuery(ctx, db, filepath.Join(dir, fmt.Sprintf("tcp%d_%s_%s.log", port, feature, tld)), query, tld, feature); err != nil {
				return err
			}
		}
		if feature == "MX" && run.Config.Has("tls") {
			query := "SELECT 'tls',domain,host,ip4,smtp4,tls4 FROM go_joined WHERE tld=? AND type=? AND ip4!='n/a' UNION ALL SELECT 'tls',domain,host,ip6,smtp6,tls6 FROM go_joined WHERE tld=? AND type=? AND ip6!='n/a' ORDER BY 2,3,4"
			if err := csvQuery(ctx, db, filepath.Join(dir, "tls_MX_"+tld+".log"), query, tld, feature, tld, feature); err != nil {
				return err
			}
		}
	}
	if run.Config.Has("soa") {
		if err := csvQuery(ctx, db, filepath.Join(dir, "soa_NS_"+tld+".log"), "SELECT 'soa',host,primaryBySOA,primaryByRank,primaryInHouse,secondary,total,soa FROM soa WHERE tld=? ORDER BY host", tld); err != nil {
			return err
		}
	}
	manifest := Manifest{run.ID, run.Date, run.InputHash, run.ConfigHash, time.Now().UTC().Format(time.RFC3339), version, run.Config}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json"), append(raw, '\n'), 0600)
}

func csvQuery(ctx context.Context, db *sql.DB, path, query string, args ...any) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	writer := csv.NewWriter(f)
	writer.UseCRLF = true
	for rows.Next() {
		if err = rows.Scan(pointers...); err != nil {
			return err
		}
		record := make([]string, len(columns))
		for i, v := range values {
			record[i] = csvValue(v)
		}
		if err = writer.Write(record); err != nil {
			return err
		}
	}
	writer.Flush()
	return errors.Join(rows.Err(), writer.Error(), f.Sync())
}
func csvValue(v any) string {
	switch x := v.(type) {
	case nil:
		return NA
	case []byte:
		return string(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }
