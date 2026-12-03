package web

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// OpenDemo returns explicitly illustrative data, never a live crawler dataset.
func OpenDemo() (*sql.DB, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*sql.DB, error) { db.Close(); return nil, err }
	schema := `
 CREATE TABLE HostData(date TEXT,country TEXT,tld TEXT,type TEXT,hosts INTEGER,hosts4 INTEGER,hosts6 INTEGER,dualstack INTEGER,noip INTEGER,pinghosts INTEGER,faster INTEGER,ping4 REAL,ping6 REAL,pathhosts INTEGER,fewer INTEGER,hops4 INTEGER,hops6 INTEGER);
 CREATE TABLE DomainPenetration(date TEXT,country TEXT,tld TEXT,domains INTEGER,domains6 INTEGER,www INTEGER,ns INTEGER,mx INTEGER,ntp INTEGER);
 CREATE TABLE Reachability(date TEXT,country TEXT,tld TEXT,service TEXT,hosts4 INTEGER,hosts6 INTEGER,reach4 INTEGER,reach6 INTEGER);
 CREATE TABLE Domains(date TEXT,domain TEXT,country TEXT,www_hosts INTEGER,www_hosts6 INTEGER,mx_hosts INTEGER,mx_hosts6 INTEGER,ns_hosts INTEGER,ns_hosts6 INTEGER,ntp_hosts INTEGER,ntp_hosts6 INTEGER,http4 INTEGER,http6 INTEGER,https4 INTEGER,https6 INTEGER,smtp4 INTEGER,smtp6 INTEGER,faster INTEGER,pingratio REAL,fewer INTEGER,hopratio REAL);
 `
	if _, err = db.Exec(schema); err != nil {
		return fail(err)
	}
	tx, err := db.Begin()
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	for month, date := range []string{"2026-09-01", "2026-10-01", "2026-11-01", "2026-12-01"} {
		for i, country := range []string{"GB", "US", "DE", "FR", "NL", "JP", "AU", "CA", "IN", "BR"} {
			for _, tld := range []string{"com", "org"} {
				for j, kind := range []string{"WWW", "MX", "NS", "NTP"} {
					hosts := 1000 + i*100 + j*50
					dual := 300 + i*35 + month*50
					v6only := 10 + month
					v4only := hosts - dual - v6only
					measured := dual - 10
					_, err = tx.Exec("INSERT INTO HostData VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", date, country, tld, kind, hosts, v4only, v6only, dual, 0, measured, measured*3/5, float64(measured)*20, float64(measured)*18, measured, measured*2/3, measured*14, measured*12)
					if err != nil {
						return fail(err)
					}
				}
				_, err = tx.Exec("INSERT INTO DomainPenetration VALUES (?,?,?,?,?,?,?,?,?)", date, country, tld, 1000+i*100, 400+month*60, 350+month*40, 300+month*30, 200+month*20, 50+month*5)
				if err != nil {
					return fail(err)
				}
				for _, service := range []string{"HTTP", "HTTPS", "SMTPS"} {
					_, err = tx.Exec("INSERT INTO Reachability VALUES (?,?,?,?,?,?,?,?)", date, country, tld, service, 1000+i*100, 400+month*60, 950+i*95, 380+month*57)
					if err != nil {
						return fail(err)
					}
				}
			}
		}
		for i, domain := range []string{"example.com", "example.net", "example.org"} {
			country := []string{"GB", "US", "DE"}[i]
			_, err = tx.Exec("INSERT INTO Domains VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", date, domain, country, 3, 2, 2, 1, 2, 2, 2, 1, 3, 2, 3, 2, 2, 1, 3, 0.9, 4, 0.85)
			if err != nil {
				return fail(err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return fail(err)
	}
	if _, err = db.Exec("PRAGMA query_only=ON"); err != nil {
		return fail(fmt.Errorf("demo database: %w", err))
	}
	return db, nil
}
