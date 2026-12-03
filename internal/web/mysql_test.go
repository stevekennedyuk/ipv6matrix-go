package web

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestMySQLAPIIntegration(t *testing.T) {
	raw := os.Getenv("IPV6MATRIX_TEST_MYSQL_DSN")
	if raw == "" {
		t.Skip("IPV6MATRIX_TEST_MYSQL_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	cfg.MultiStatements = true
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ipv6matrix_web_test_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP DATABASE `" + name + "`"); admin.Close() })
	cfg.DBName = name
	setup, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { setup.Close() })
	schema, err := os.ReadFile(filepath.Join("..", "..", "schema", "mysql.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = setup.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	_, err = setup.Exec(`INSERT INTO HostData(date,country,tld,type,hosts,hosts4,hosts6,dualstack,pinghosts,faster,ping4,ping6,pathhosts,fewer,hops4,hops6) VALUES ('2026-12-01','GB','com','WWW',100,30,10,60,50,30,1000,900,50,25,700,600);
 INSERT INTO DomainPenetration VALUES ('2026-12-01','GB','com',100,70,60,50,40,10);
 INSERT INTO Reachability VALUES ('2026-12-01','GB','com','HTTP',90,70,85,65);
 INSERT INTO Domains(date,domain,country,www_hosts,www_hosts6) VALUES ('2026-12-01','example.com','GB',3,2);`)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MultiStatements = false
	t.Setenv("IPV6MATRIX_WEB_TEST_DSN", cfg.FormatDSN())
	db, err := OpenDatabase("IPV6MATRIX_WEB_TEST_DSN")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	server, err := New(Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/json/hosts/group-country", "/json/dualstack", "/json/domains", "/json/ping", "/json/path", "/json/reach/group-service", "/json/country-gb", "/json/domain-example.com", "/csv/hosts", "/xml/hosts", "/html/hosts"} {
		w := get(t, server, path, "")
		if w.Code != 200 {
			t.Fatalf("%s => %d %s", path, w.Code, w.Body.String())
		}
	}
	values := decode(t, get(t, server, "/json/hosts/group-country", ""))["2026-12-01"].(map[string]any)["GB"].(map[string]any)
	if values["hosts"] != float64(100) || values["hosts6"] != float64(70) {
		t.Fatalf("MySQL numeric/date normalisation failed: %v", values)
	}
	var domains []string
	response := get(t, server, "/json/domain/search-exa", "")
	if err = json.Unmarshal(response.Body.Bytes(), &domains); err != nil || len(domains) != 1 || domains[0] != "example.com" {
		t.Fatal("domain search failed", response.Body.String(), err)
	}
}
