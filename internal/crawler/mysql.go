package crawler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

func OpenMySQL(ctx context.Context, env string) (*sql.DB, error) {
	if env == "" {
		return nil, nil
	}
	dsn := os.Getenv(env)
	if dsn == "" {
		return nil, fmt.Errorf("MySQL DSN environment variable %s is empty", env)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid MySQL DSN in %s", env)
	}
	cfg.MultiStatements = false
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 30 * time.Second
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(2)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("MySQL connection failed: %w", err)
	}
	return db, nil
}

func validateMySQL(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT TABLE_NAME,ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()")
	if err != nil {
		return err
	}
	defer rows.Close()
	engines := map[string]string{}
	for rows.Next() {
		var name string
		var engine sql.NullString
		if err = rows.Scan(&name, &engine); err != nil {
			return err
		}
		engines[strings.ToLower(name)] = strings.ToLower(engine.String)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, table := range []string{"domains", "domainpenetration", "hostdata", "reachability", "crawlexports"} {
		if engines[table] != "innodb" {
			return fmt.Errorf("MySQL export requires InnoDB %s; initialise schema/mysql.sql or apply the existing-database migration", table)
		}
	}
	return nil
}

func exportMySQL(ctx context.Context, source, destination *sql.DB, run Run, tld string) error {
	tx, err := destination.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var done int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM CrawlExports WHERE crawl_id=? AND tld=?", run.ID, tld).Scan(&done)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	copy := func(query, insert string, args ...any) error {
		return copyRows(ctx, source, tx, query, args, insert, run.Date, tld)
	}
	domainColumns := "domain,country,www_hosts,www_hosts6,ns_hosts,ns_hosts6,mx_hosts,mx_hosts6,ntp_hosts,ntp_hosts6,http4,http6,https4,https6,smtp4,smtp6,faster,pingratio,fewer,hopratio"
	// Domains has no tld column: it needs only a date prefix.
	if err = copyRows(ctx, source, tx, "SELECT "+domainColumns+" FROM go_domain_summary WHERE tld=? ORDER BY domain", []any{tld}, "INSERT INTO Domains(date,"+domainColumns+") VALUES ("+placeholders(21)+")", run.Date); err != nil {
		return err
	}
	query := `SELECT country,COUNT(*),SUM(www_hosts6>0 OR ns_hosts6>0 OR mx_hosts6>0 OR ntp_hosts6>0),SUM(www_hosts6>0),SUM(ns_hosts6>0),SUM(mx_hosts6>0),SUM(ntp_hosts6>0) FROM go_domain_summary WHERE tld=? GROUP BY country`
	if err = copy(query, "INSERT INTO DomainPenetration(date,tld,country,domains,domains6,www,ns,mx,ntp) VALUES ("+placeholders(9)+")", tld); err != nil {
		return err
	}
	query = `SELECT country_code,type,COUNT(*),SUM(ip4!='n/a' AND ip6='n/a'),SUM(ip4='n/a' AND ip6!='n/a'),SUM(ip4!='n/a' AND ip6!='n/a'),SUM(ip4='n/a' AND ip6='n/a') FROM go_joined WHERE tld=? AND country_code NOT IN ('n/a','ZZ') GROUP BY country_code,type`
	if err = copy(query, "INSERT INTO HostData(date,tld,country,type,hosts,hosts4,hosts6,dualstack,noip) VALUES ("+placeholders(9)+")", tld); err != nil {
		return err
	}
	for _, service := range []struct{ kind, name, column string }{{"MX", "SMTPS", "smtp"}, {"WWW", "HTTP", "http"}, {"WWW", "HTTPS", "https"}} {
		query = fmt.Sprintf("SELECT country_code,COUNT(NULLIF(ip4,'n/a')),COUNT(NULLIF(ip6,'n/a')),SUM(%s4='True'),SUM(%s6='True') FROM go_joined WHERE tld=? AND type=? AND country_code NOT IN ('n/a','ZZ') GROUP BY country_code", service.column, service.column)
		if err = copyRows(ctx, source, tx, query, []any{tld, service.kind}, "INSERT INTO Reachability(date,tld,service,country,hosts4,hosts6,reach4,reach6) VALUES ("+placeholders(8)+")", run.Date, tld, service.name); err != nil {
			return err
		}
	}
	if run.Config.Has("ping") {
		query = "SELECT COUNT(*),SUM(avg4>avg6),SUM(avg4),SUM(avg6),country_code,type FROM go_host_metrics WHERE tld=? AND country_code NOT IN ('n/a','ZZ') AND avg4 IS NOT NULL AND avg6 IS NOT NULL GROUP BY country_code,type"
		if err = updateHostMetrics(ctx, source, tx, query, "UPDATE HostData SET pinghosts=?,faster=?,ping4=?,ping6=? WHERE country=? AND type=? AND date=? AND tld=?", run.Date, tld); err != nil {
			return err
		}
	}
	if run.Config.Has("path") {
		query = "SELECT COUNT(*),SUM(hops4>hops6),SUM(hops4),SUM(hops6),country_code,type FROM go_host_metrics WHERE tld=? AND country_code NOT IN ('n/a','ZZ') AND hops4 IS NOT NULL AND hops6 IS NOT NULL GROUP BY country_code,type"
		if err = updateHostMetrics(ctx, source, tx, query, "UPDATE HostData SET pathhosts=?,fewer=?,hops4=?,hops6=? WHERE country=? AND type=? AND date=? AND tld=?", run.Date, tld); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO CrawlExports(crawl_id,tld,date) VALUES (?,?,?)", run.ID, tld, run.Date); err != nil {
		return err
	}
	return tx.Commit()
}

func copyRows(ctx context.Context, source *sql.DB, tx *sql.Tx, query string, args []any, insert string, prefix ...any) error {
	return transferRows(ctx, source, tx, query, args, insert, func(values []any) []any { return append(append([]any{}, prefix...), values...) })
}
func updateHostMetrics(ctx context.Context, source *sql.DB, tx *sql.Tx, query, update, date, tld string) error {
	return transferRows(ctx, source, tx, query, []any{tld}, update, func(values []any) []any { return append(values, date, tld) })
}
func transferRows(ctx context.Context, source *sql.DB, tx *sql.Tx, query string, args []any, statement string, transform func([]any) []any) error {
	rows, err := source.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, statement)
	if err != nil {
		return err
	}
	defer stmt.Close()
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	for rows.Next() {
		if err = rows.Scan(targets...); err != nil {
			return err
		}
		if _, err = stmt.ExecContext(ctx, transform(values)...); err != nil {
			return err
		}
	}
	return rows.Err()
}
