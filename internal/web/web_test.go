package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func demoServer(t *testing.T) *Server {
	t.Helper()
	db, err := OpenDemo()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	server, err := New(Options{DB: db, Demo: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return server
}
func get(t *testing.T, s http.Handler, path, accept string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON %s: %v", w.Body.String(), err)
	}
	return out
}

func TestSummaryEndpointsAndGroupings(t *testing.T) {
	s := demoServer(t)
	for _, endpoint := range []string{"hosts", "domains", "dualstack", "ping", "path", "reach"} {
		for _, group := range []string{"country", "tld"} {
			t.Run(endpoint+"/"+group, func(t *testing.T) {
				w := get(t, s, "/json/"+endpoint+"/group-"+group, "")
				if w.Code != 200 {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
				dates := decode(t, w)
				if len(dates) != 4 {
					t.Fatal("missing historical dates")
				}
				row := dates["2026-12-01"].(map[string]any)
				if len(row) == 0 {
					t.Fatal("empty grouped result")
				}
			})
		}
	}
	for _, endpoint := range []string{"hosts", "dualstack", "ping", "path"} {
		if w := get(t, s, "/json/"+endpoint+"/group-type", ""); w.Code != 200 {
			t.Fatal(endpoint, w.Code, w.Body.String())
		}
	}
	if w := get(t, s, "/json/reach/group-service", ""); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func TestCountryDomainAndSearchCompatibility(t *testing.T) {
	s := demoServer(t)
	w := get(t, s, "/json/country-gb", "")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if decode(t, w)["2026-12-01"].(map[string]any)["GB"] == nil {
		t.Fatal("country response is not nested by date/country")
	}
	w = get(t, s, "/json/domain-example.com", "")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if decode(t, w)["2026-12-01"].(map[string]any)["example.com"] == nil {
		t.Fatal("domain response lost nesting")
	}
	w = get(t, s, "/json/domain/search-exa", "")
	var domains []string
	if err := json.Unmarshal(w.Body.Bytes(), &domains); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(domains, []string{"example.com", "example.net", "example.org"}) {
		t.Fatal(domains)
	}
	w = get(t, s, "/json/hosts/group-country/country-gb?types=WWW&tlds=com&from=2026-11-01&to=2026-12-01", "")
	if w.Code != 200 || len(decode(t, w)) != 2 {
		t.Fatal("filters did not apply", w.Body.String())
	}
	w = get(t, s, "/json/path/group-type", "")
	row := decode(t, w)["2026-12-01"].(map[string]any)["WWW"].(map[string]any)
	if row["hopratio"].(float64) <= 0 || row["hopratio"].(float64) >= 1 {
		t.Fatal("hop ratio was truncated to an integer")
	}
}

func TestFormatsAndAcceptNegotiation(t *testing.T) {
	s := demoServer(t)
	for _, item := range []struct{ format, accept, kind string }{{"json", "", "application/json"}, {"xml", "", "application/xml"}, {"html", "", "text/html"}, {"csv", "", "text/csv"}, {"data", "application/json", "application/json"}, {"data", "application/xml", "application/xml"}, {"data", "text/html", "text/html"}, {"data", "text/plain", "text/csv"}, {"data", "*/*", "application/json"}} {
		t.Run(item.format+item.accept, func(t *testing.T) {
			w := get(t, s, "/"+item.format+"/hosts", item.accept)
			if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), item.kind) {
				t.Fatal(w.Code, w.Header(), w.Body.String())
			}
			switch item.kind {
			case "application/json":
				decode(t, w)
			case "application/xml":
				var response struct{ XMLName xml.Name }
				if err := xml.Unmarshal(w.Body.Bytes(), &response); err != nil || response.XMLName.Local != "response" {
					t.Fatal("invalid XML", err)
				}
			case "text/csv":
				rows, err := csv.NewReader(w.Body).ReadAll()
				if err != nil || rows[0][0] != "date" || len(rows) != 5 {
					t.Fatal("invalid CSV", rows, err)
				}
			case "text/html":
				if !strings.Contains(w.Body.String(), "<table>") {
					t.Fatal("missing HTML table")
				}
			}
		})
	}
	if w := get(t, s, "/data/hosts", "image/png"); w.Code != 406 {
		t.Fatal("unsupported Accept did not return 406")
	}
}

func TestAcceptQualityAndExplicitExclusions(t *testing.T) {
	for header, want := range map[string]string{"application/json;q=0,text/html;q=0.8": "html", "application/json;q=0,*/*;q=1": "xml", "text/*;q=0.4,application/json;q=0.9": "json", "text/csv;q=1,application/json;q=0.5": "csv"} {
		got, ok := negotiate(header)
		if !ok || got != want {
			t.Fatalf("%s => %s", header, got)
		}
	}
}

func TestInvalidFiltersAndURIs(t *testing.T) {
	s := demoServer(t)
	paths := []string{"/json/unknown", "/json/hosts/group-bogus", "/json/domains/group-type", "/json/reach?types=WWW", "/json/hosts?min-sample=-1", "/json/hosts?min-sample=NaN", "/json/hosts?min-sample=9007199254740992", "/json/hosts?types=WWW&types=MX", "/json/hosts?tlds=", "/json/hosts?types=%zz", "/json/hosts?from=not-a-date", "/json/hosts?from=2026-12-01&to=2026-11-01", "/json/hosts/group-country/country-INVALID", "/json/hosts/group-country/extra"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			w := get(t, s, path, "")
			if w.Code != 400 {
				t.Fatalf("%d: %s", w.Code, w.Body.String())
			}
		})
	}
	if w := get(t, s, "/json/domain/search-missing", ""); w.Code != 400 || !strings.Contains(w.Body.String(), "Empty query") {
		t.Fatal("empty result contract changed")
	}
}

func TestQueryValuesNeverBecomeSQL(t *testing.T) {
	input := "com') OR 1=1 --"
	q, err := BuildSummary("hosts", "country", "GB", url.Values{"tlds": {input}, "min-sample": {"10"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(q.SQL, input) || !reflect.DeepEqual(q.Args, []any{"GB", input, int64(10)}) {
		t.Fatal(q)
	}
	q, err = BuildSearch("exa%_!")
	if err != nil || q.Args[0] != "exa!%!_!!%" {
		t.Fatal("LIKE wildcards were not escaped", q, err)
	}
	if _, err = BuildSummary("hosts", "country; DROP TABLE Domains", "", nil); err == nil {
		t.Fatal("request-controlled SQL identifier accepted")
	}
}

func TestHTMLXMLAndCSVValueEscaping(t *testing.T) {
	value := "<script>alert(1)</script>,\"quoted\"\nsecond line"
	result := Result{[]string{"domain"}, []map[string]any{{"domain": value}}}
	html, _, err := render("html", result, nil)
	if err != nil || strings.Contains(string(html), "<script>") {
		t.Fatal("HTML injection", err)
	}
	raw, _, err := render("xml", result, nil)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Rows []struct {
			Domain string `xml:"domain"`
		} `xml:"row"`
	}
	if err = xml.Unmarshal(raw, &response); err != nil || response.Rows[0].Domain != value {
		t.Fatal("XML roundtrip failed", err)
	}
	raw, _, err = render("csv", result, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	if err != nil || rows[1][0] != value {
		t.Fatal("CSV roundtrip failed", err)
	}
}

func TestPagesEmbeddedAssetsMethodsAndModes(t *testing.T) {
	s := demoServer(t)
	home := get(t, s, "/", "").Body.String()
	if !strings.Contains(home, "<%= sub %>") || strings.Contains(home, "&lt;%= sub") {
		t.Fatal("client-side templates were escaped by the server")
	}
	for _, path := range []string{"/", "/hosts", "/hosts/country-gb", "/dualstack", "/ping", "/path", "/reach", "/domains", "/domain", "/domain-example.com", "/country-gb", "/about", "/api", "/credits"} {
		w := get(t, s, path, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<title>IPv6Matrix") || !strings.Contains(w.Body.String(), "Demo data") {
			t.Fatalf("page %s => %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/favicon.ico", "/css/style.css", "/js/visual-app.js", "/js/visual/static/world.json", "/images/logo.png", "/font/fontello.woff"} {
		if w := get(t, s, path, ""); w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("missing embedded asset %s", path)
		}
	}
	first := get(t, s, "/css/style.css", "")
	r := httptest.NewRequest("GET", "/css/style.css", nil)
	r.Header.Set("If-None-Match", first.Header().Get("ETag"))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 304 {
		t.Fatal("asset ETag ignored")
	}
	for _, path := range []string{"/.git/config", "/config.json", "/templates/index.gohtml", "/js/../README.md", "/not-found", "/domain-%3Cimg%20src=x%20onerror=alert(1)%3E"} {
		if w := get(t, s, path, ""); w.Code != 404 {
			t.Fatalf("private/unrecognised path exposed: %s", path)
		}
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/json/hosts", nil))
	if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
		t.Fatal("unsupported method accepted")
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("HEAD", "/json/hosts", nil))
	if w.Code != 200 || w.Body.Len() != 0 {
		t.Fatal("HEAD returned a body")
	}
	api, err := New(Options{Mode: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if get(t, api, "/", "").Code != 404 {
		t.Fatal("API-only mode serves pages")
	}
	pages, err := New(Options{Mode: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if get(t, pages, "/json/hosts", "").Code != 404 {
		t.Fatal("web-only mode serves API")
	}
	if get(t, pages, "/readyz", "").Code != 200 {
		t.Fatal("web-only readiness incorrectly depends on a database")
	}
}

func TestSubdomainAPIAndDatabaseOutages(t *testing.T) {
	s := demoServer(t)
	r := httptest.NewRequest("GET", "http://json.ipv6matrix.example/hosts/group-country", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	decode(t, w)
	s.options.DB.Close()
	for _, path := range []string{"/json/hosts", "/readyz"} {
		w = get(t, s, path, "")
		if w.Code != 503 || strings.Contains(w.Body.String(), "sql:") || strings.Contains(w.Body.String(), "closed") {
			t.Fatal("database error leaked", w.Body.String())
		}
	}
	if get(t, s, "/about", "").Code != 200 || get(t, s, "/healthz", "").Code != 200 {
		t.Fatal("database outage broke the webserver")
	}
}

func TestLimitsAndRequestCancellation(t *testing.T) {
	s := demoServer(t)
	s.options.MaxRows = 1
	if w := get(t, s, "/json/hosts", ""); w.Code != 413 {
		t.Fatal("row limit not enforced", w.Code, w.Body.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("GET", "/json/hosts", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatal("cancelled query was not handled", w.Code)
	}
}
