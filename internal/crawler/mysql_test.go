package crawler

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// This exercises publication SQL and real rollback locally. MySQL-specific
// schema/driver behaviour remains covered by the opt-in integration tests below.
func sqliteSummaryDestination(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	tables := []struct{ name, columns, key string }{
		{"Domains", "date,domain,country,www_hosts,www_hosts6,ns_hosts,ns_hosts6,mx_hosts,mx_hosts6,ntp_hosts,ntp_hosts6,http4,http6,https4,https6,smtp4,smtp6,faster,pingratio,fewer,hopratio", "date,domain"},
		{"DomainPenetration", "date,tld,country,domains,domains6,www,ns,mx,ntp", "date,tld,country"},
		{"HostData", "date,tld,country,type,hosts,hosts4,hosts6,dualstack,noip,pinghosts,faster,ping4,ping6,pathhosts,fewer,hops4,hops6", "date,tld,country,type"},
		{"Reachability", "date,tld,service,country,hosts4,hosts6,reach4,reach6", "date,tld,country,service"},
		{"CrawlExports", "crawl_id,tld,date", "crawl_id,tld"},
	}
	for _, table := range tables {
		var columns []string
		for _, column := range strings.Split(table.columns, ",") {
			columns = append(columns, column+" DEFAULT 0")
		}
		if _, err = db.Exec("CREATE TABLE " + table.name + " (" + strings.Join(columns, ",") + ",PRIMARY KEY(" + table.key + "))"); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestSummaryPublicationSQLAndIdempotency(t *testing.T) {
	destination := sqliteSummaryDestination(t)
	c, source, run, resolver, measurer := fixture(t)
	if err := collect(t, c, source, resolver, measurer); err != nil {
		t.Fatal(err)
	}
	if _, err := source.DB.Exec(summarySQL); err != nil {
		t.Fatal(err)
	}
	for repeat := 0; repeat < 2; repeat++ {
		for _, tld := range []string{"com", "uk"} {
			if err := exportMySQL(context.Background(), source.DB, destination, run, tld); err != nil {
				t.Fatal(err)
			}
		}
	}
	for table, want := range map[string]int{"Domains": 2, "DomainPenetration": 2, "HostData": 8, "Reachability": 6, "CrawlExports": 2} {
		if got := scalar(t, destination, "SELECT COUNT(*) FROM "+table); got != want {
			t.Fatalf("%s: got %d want %d", table, got, want)
		}
	}
	var pingRatio, hopRatio float64
	var count, faster int
	if err := destination.QueryRow("SELECT pingratio,hopratio,faster FROM Domains WHERE domain='a.com'").Scan(&pingRatio, &hopRatio, &faster); err != nil {
		t.Fatal(err)
	}
	if pingRatio != 2 || hopRatio != 0.5 || faster != 0 {
		t.Fatalf("invalid domain comparison %v %v %v", pingRatio, hopRatio, faster)
	}
	if err := destination.QueryRow("SELECT pinghosts FROM HostData WHERE tld='com' AND type='MX'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("shared service host duplicated or omitted")
	}
}

func TestSummaryPublicationRollback(t *testing.T) {
	destination := sqliteSummaryDestination(t)
	c, source, run, resolver, measurer := fixture(t)
	if err := collect(t, c, source, resolver, measurer); err != nil {
		t.Fatal(err)
	}
	if _, err := source.DB.Exec(summarySQL); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.Exec("CREATE TRIGGER fail_summary BEFORE INSERT ON HostData BEGIN SELECT RAISE(ABORT,'fixture failure'); END"); err != nil {
		t.Fatal(err)
	}
	if err := exportMySQL(context.Background(), source.DB, destination, run, "com"); err == nil {
		t.Fatal("publication error swallowed")
	}
	for _, table := range []string{"Domains", "DomainPenetration", "HostData", "Reachability", "CrawlExports"} {
		if scalar(t, destination, "SELECT COUNT(*) FROM "+table) != 0 {
			t.Fatal("partial publication in", table)
		}
	}
	if _, err := destination.Exec("DROP TRIGGER fail_summary"); err != nil {
		t.Fatal(err)
	}
	if err := exportMySQL(context.Background(), source.DB, destination, run, "com"); err != nil {
		t.Fatal(err)
	}
}

func mysqlFixture(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("IPV6MATRIX_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("IPV6MATRIX_TEST_MYSQL_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	cfg.MultiStatements = true
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ipv6matrix_go_test_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP DATABASE `" + name + "`"); admin.Close() })
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile(filepath.Join("..", "..", "schema", "mysql.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestMySQLExportAndResume(t *testing.T) {
	db := mysqlFixture(t)
	c, store, run, resolver, measurer := fixture(t)
	if err := collect(t, c, store, resolver, measurer); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := Export(context.Background(), store, run, c.OutputDir, db, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if scalar(t, db, "SELECT COUNT(*) FROM Domains") != 2 || scalar(t, db, "SELECT COUNT(*) FROM CrawlExports") != 2 {
		t.Fatal("duplicate or missing daily summaries")
	}
	if scalar(t, db, "SELECT SUM(pinghosts) FROM HostData WHERE type='MX'") != 2 {
		t.Fatal("shared service host measurements lost")
	}
}

func TestMySQLRollbackAndRetry(t *testing.T) {
	db := mysqlFixture(t)
	c, store, run, resolver, measurer := fixture(t)
	if err := collect(t, c, store, resolver, measurer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER fail_export BEFORE INSERT ON HostData FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture failure'"); err != nil {
		t.Fatal(err)
	}
	if err := Export(context.Background(), store, run, c.OutputDir, db, "test"); err == nil {
		t.Fatal("failed transaction accepted")
	}
	for _, table := range []string{"Domains", "DomainPenetration", "HostData", "Reachability", "CrawlExports"} {
		if scalar(t, db, "SELECT COUNT(*) FROM "+table) != 0 {
			t.Fatal("partial data committed to", table)
		}
	}
	if _, err := db.Exec("DROP TRIGGER fail_export"); err != nil {
		t.Fatal(err)
	}
	if err := Export(context.Background(), store, run, c.OutputDir, db, "test"); err != nil {
		t.Fatal("retry failed:", err)
	}
}

func TestMySQLRejectsNontransactionalTables(t *testing.T) {
	db := mysqlFixture(t)
	if _, err := db.Exec("ALTER TABLE HostData ENGINE=MyISAM"); err != nil {
		t.Fatal(err)
	}
	if err := validateMySQL(context.Background(), db); err == nil {
		t.Fatal("nontransactional table accepted")
	}
}
