# IPv6 Matrix in Go

A Go implementation of the [IPv6 Matrix project](https://github.com/Internet-Society-UK/ipv6matrix).
It discovers NS and MX records, generates WWW and NTP hostnames, resolves one IPv4
and IPv6 address per host, measures each unique IP once, and exports CSV files
and optional daily MySQL summaries. A separate Go HTTP server serves the existing
visualisations and public data API from embedded templates and static assets.

Validate the crawler against representative production crawls before replacing
the Python deployment. The webserver preserves the original browser visualisations
while replacing the Node/Express/Pug server with Go.
Automated tests use fixtures and local network services, not a million-domain crawl.

## Build and run

Use the Go version specified in `go.mod` on macOS or Linux. SQLite is compiled
into the binary without a C compiler dependency.

```sh
make build
cp config.example.json config.json
mkdir -p domains
printf 'example.com\n' > domains/sample.txt
./bin/ipv6matrix-go -config config.json -check
./bin/ipv6matrix-go -config config.json
```

Every regular, non-hidden file in `input_dir` must contain one domain per line.
Blank lines and lines starting with `#` are ignored. Domains are normalised to
lowercase ASCII/IDNA, deduplicated across files and checked against the blacklist.
Invalid input stops the crawl with the file and line number. Paths are relative
to the configuration file; `~/` is expanded.

The example enables DNS, reverse DNS, TCP, SMTP, SOA and IPv6 prefix classification.
Ping, traceroute and GeoIP are optional. An empty `dns_servers` list uses the
system resolver configuration. For large crawls, configure a suitable local
recursive resolver; entries accept IPv4/IPv6 literals or address:port, such as
`127.0.0.1:53` and `[::1]:53`.

DNS transport/server failures are retried using `dns_attempts`. NXDOMAIN and
successful responses without the requested record are definitive absences.
Persistent resolver failures stop the stage without recording it as complete.
Truncated UDP answers are retried over TCP; CNAME chains have a bounded depth.

## Website and data API

`make build` now builds two independent binaries: `bin/ipv6matrix-go` for crawling
and `bin/ipv6matrix-web` for the website/API. No Node.js, npm, Pug compiler, or
external static directory is needed to build or run the website. Browser charts
continue to use the bundled JavaScript libraries from the original project.

Preview the complete site with explicitly labelled, illustrative data:

```sh
./bin/ipv6matrix-web -demo -listen 127.0.0.1:3000
```

Open `http://127.0.0.1:3000/`. Demo mode is separate from live data and writes no
crawler state. It supplies sample history for the map, graphs, tables, country
views and domain searches (`example.com`, `example.net`, `example.org`).

For real summaries, set `IPV6MATRIX_MYSQL_DSN` and start the server without
`-demo`. Use a SELECT-only MySQL account, separate from the crawler's publishing
account. `-mysql-dsn-env` selects another variable name. No database is required
for static pages: if it is unconfigured or unavailable, the API returns a safe
503 and the interface displays a data-unavailable message. Connections recover
through the database pool without restarting the webserver.

```sh
./bin/ipv6matrix-web -listen 127.0.0.1:3000
```

The default bind address is loopback. For deployment, place a reverse proxy with
TLS in front of it, preserve the Host header for format subdomains, and configure
`deploy/ipv6matrix-web.service` for your service account and install path. Its
`/etc/ipv6matrix-web.env` file should supply the DSN. The webserver requires no
raw-socket privileges and is independent of crawl execution.

### Web routes

The original `/`, `/hosts`, `/dualstack`, `/ping`, `/path`, `/reach`, `/domains`,
`/domain`, `/domain-<domain>` and `/country-<code>` pages are served, including
metric-specific `/hosts/country-GB` style deep links. `/about`, `/api` and
`/credits` are native Go-rendered pages. The preserved interface also has
small-screen navigation/layout overrides and no automatic third-party font or
analytics requests.

### API routes

`/json`, `/xml`, `/html` and `/csv` select the data format. `/data` negotiates
using the `Accept` header; absent/wildcard headers default to JSON and unsupported
types return 406. Format subdomains such as `json.example.org/hosts` work when
the proxy preserves the original Host. The API documentation is served at `/api`.

| Resource | Groupings |
| --- | --- |
| `/json/hosts` | `country`, `tld`, `type` |
| `/json/dualstack` | `country`, `tld`, `type` |
| `/json/ping` | `country`, `tld`, `type` |
| `/json/path` | `country`, `tld`, `type` |
| `/json/domains` | `country`, `tld` |
| `/json/reach` | `country`, `tld`, `service` |

Append `/group-country` and optionally `/country-GB`. Host metrics accept a
comma-separated `types` filter, and summaries accept `tlds` and non-negative
`min-sample`. `from=YYYY-MM-DD` and `to=YYYY-MM-DD` limit summary/domain history.
JSON retains the date/group hierarchy expected by the visualisations, with ISO
`YYYY-MM-DD` date keys and numeric measurement values. CSV uses proper quoting,
XML is escaped, and the HTML format renders an escaped data table.

Domain detail: `/json/domain-example.com` (nested by date, then domain).
Domain autocomplete: `/json/domain/search-exa` (a flat, sorted list, at most
20 results). Search wildcard characters are treated literally.
Country overview: `/json/country-GB` (nested by date, then country).

Invalid filters and empty results return 400; oversized results return 413;
database/query failures return 503 without exposing SQL or connection details.
`-query-timeout` defaults to 10 seconds and `-max-rows` to 100000. Narrow filters
when a result is too large. The API only executes parameterised SELECT queries.

`/healthz` checks the HTTP process. `/readyz` checks database connectivity for
API/all modes, and page readiness in `-mode web`. `-mode api` excludes the UI;
`-mode web` excludes API endpoints for deployments routing them separately.
Static assets have ETags; GET and HEAD are supported. Other methods return 405.

## Optional measurements

Add metric names to `metrics`:

- `ping`: ICMP minimum, average, maximum and jitter. Missing measurements remain
  SQL NULL, not zero latency. Jitter is the mean absolute difference between
  successive received round-trip times.
- `path`: traceroute through `mtr-packet`, installed through your distribution's
  mtr package. Set `mtr_packet` if it is not on PATH. `max_ttl` is inclusive;
  optional `local_ipv4` and `local_ipv6` select source addresses.
- `geoip`: configure `city_db` and `asn_db` with MaxMind GeoLite2 City and ASN
  `.mmdb` files. These are not included. Geography follows the original IPv4
  attribution: IPv6-only hosts have unknown geography.
- `ip6Type`: classify against `prefix_file` using the longest matching prefix.

Ping and traceroute require raw socket privileges. The example Linux service in
`deploy/ipv6matrix-go.service` grants `CAP_NET_RAW` to a dedicated service account.
Configure its paths, account and permissions before installing it. It is not
installed automatically. macOS may require elevated privileges for raw ICMP.
DNS and TCP measurements do not require raw sockets.

`tcp80` and `tcp443` check TCP connection establishment, not HTTP responses or
HTTPS certificate validity. `tcp25` requires an SMTP greeting and successful
EHLO/HELO. `tls` additionally checks STARTTLS negotiation and requires `tcp25`.
Certificate trust is deliberately not evaluated because probes connect to IP
addresses. Sockets have deadlines and respect cancellation.

## State and recovery

`state_db` is a Go-owned SQLite database. Do not point it at a Python `ips.db`;
legacy databases are rejected. The familiar `job`, `soa`, `ip4`, `ip6`, `ping`,
`rdns`, `tcp` and `tracert` tables remain available for inspection, alongside Go
metadata and indexed work queues.

Workers are bounded by `workers`, and work is loaded in `batch_size` chunks.
One SQLite connection serialises atomic writes. Domain jobs, address pairs, and
all measurements for an IP each commit with their checkpoint. An OS file lock
prevents simultaneous processes sharing a state database. Interrupting the
process leaves completed work intact. Run the same command to resume with the
original UTC run ID.

Configuration, input files, blacklist and enabled reference data are fingerprinted.
Changes during a crawl are rejected. Start a new crawl with a new `state_db`, or
archive the previous database while the crawler is stopped. A `.lock` file can
remain after shutdown: the lock belongs to the process, not the file's existence.
Do not move a database while it is open.

## Exports and compatibility

Output is written to `output_dir/<tld>/<run_id>/`, using existing names and column
layouts such as `WWW_com.log`, `ping_WWW_com.log` and `soa_NS_com.log`. CSV is
streamed with proper quoting and `n/a` for missing values. A directory is
published only after its files have been written. Existing output must have a
matching manifest to be reused. Hidden `.*-partial-*` directories from a hard
crash are incomplete and can be removed while the crawler is stopped.

Every TLD has `manifest.json` with its run ID, date, build version, configuration
and SHA-256 fingerprints. MySQL passwords are not included.

Re-export a completed database without probing or requiring the original input files:

```sh
./bin/ipv6matrix-go -config config.json -export-only
```

The stored configuration determines measurement files. The current configuration
selects the state database, output destination and optional MySQL connection.
Incomplete states cannot be exported.

Compatibility is at the schema and CSV layout level, not byte-for-byte or exact
historical measurement parity. Deliberate corrections include:

- Absent NS/MX records do not count as actual hosts.
- Ping comparisons require successful measurements in both families.
- Hosts shared across service types retain samples for each type.
- IPv6 maximum ping, GeoIP latitude and valid zero coordinates are preserved.
- Domain geography deterministically prefers known WWW geography, then NS, MX
  and NTP, rather than taking an arbitrary database row.
- Traceroute MTU is unknown: `mtr-packet` does not discover it, so no fabricated
  1500-byte value is substituted.

Configuration uses JSON rather than `config.props`. No Python runtime is needed.
The Go webserver can read the same MySQL summaries as the original frontend.

## MySQL publication

Initialise a **new, empty** database with `schema/mysql.sql`. Its DROP TABLE
statements make it unsuitable for upgrading existing data. Back up existing
staging/live databases and apply `schema/001_transactional_exports.sql`, after
checking for duplicate logical keys as described in the original project's
README. If the domain column is still 128 characters wide, also apply
`schema/002_domain_length.sql`. DDL auto-commits. The crawler never applies
migrations automatically.

Set `mysql_dsn_env` to `IPV6MATRIX_MYSQL_DSN`, and put a MySQL driver DSN in that
environment variable. An isolated staging connection has the form
`user:password@tcp(127.0.0.1:3306)/ipv6matrix_staging`. Configure an appropriate
account and TLS settings for your deployment; do not commit connection secrets.

Each TLD's summary rows and `CrawlExports` checkpoint commit together. Insertion
errors roll back the TLD. Retries skip committed TLDs and can recover missing
CSV output independently. Only one independent crawl per date can be published
to a daily-summary database; conflicting runs raise an error rather than overwrite.

## Verification

```sh
go mod verify
go vet ./...
go test -race ./...
make build
make linux
```

Web tests cover routes, SQL filters, response formats, escaping, asset embedding,
subdomains, request limits, database outages and graceful shutdown. The MySQL CI
job also exercises the API against real MySQL to verify date/numeric decoding.

Crawler tests cover discovery, DNS transport and error handling, SMTP/STARTTLS, shared
addresses and services, cancellation, transaction rollback, file locking,
recovery, CSV output and the CLI workflow. Real ICMP and traceroute need a
separate Linux validation run; statistics and the helper protocol use fixtures.

Optional MySQL integration tests create/drop disposable databases prefixed
`ipv6matrix_go_test_`. Set `IPV6MATRIX_TEST_MYSQL_DSN` to an isolated test server
account with database/trigger creation rights. These tests cover publication,
rollback, restart and rejection of MyISAM. CI is configured for Linux/macOS
and a separate MySQL 8.0 service.

## Source acknowledgements

The measurement model, compatible schemas, original frontend templates/static
assets, blacklist and IPv6 prefix data
originate from Internet Society UK's IPv6 Matrix project. The prefix file retains
its attribution to Olivier MJ Crepin-Leblond. Existing source notices are retained;
no new licence is assigned to copied upstream files.
