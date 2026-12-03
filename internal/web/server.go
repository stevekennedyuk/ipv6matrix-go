package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

//go:embed templates/*.gohtml templates/client-templates.html static
var content embed.FS

type Options struct {
	DB           *sql.DB
	Demo         bool
	QueryTimeout time.Duration
	MaxRows      int
	Log          *slog.Logger
	Mode         string
}
type asset struct {
	data       []byte
	etag, kind string
}
type Server struct {
	options         Options
	pages           *template.Template
	assets          map[string]asset
	slots           chan struct{}
	clientTemplates template.HTML
}
type navigation struct{ Key, Path, Label string }
type pageData struct {
	Title, Page     string
	Demo            bool
	Navigation      []navigation
	ClientTemplates template.HTML
}

func New(options Options) (*Server, error) {
	if options.QueryTimeout <= 0 {
		options.QueryTimeout = 10 * time.Second
	}
	if options.MaxRows <= 0 {
		options.MaxRows = 100000
	}
	if options.Log == nil {
		options.Log = slog.Default()
	}
	if options.Mode == "" {
		options.Mode = "all"
	}
	if options.Mode != "all" && options.Mode != "api" && options.Mode != "web" {
		return nil, fmt.Errorf("mode must be all, api or web")
	}
	pages, err := template.ParseFS(content, "templates/*.gohtml")
	if err != nil {
		return nil, err
	}
	s := &Server{options: options, pages: pages, assets: map[string]asset{}, slots: make(chan struct{}, 24)}
	clientTemplates, err := content.ReadFile("templates/client-templates.html")
	if err != nil {
		return nil, err
	}
	// Fixed, bundled source only. This is never populated from request/DB values.
	// Keeping it opaque prevents html/template escaping Underscore's <% markers.
	s.clientTemplates = template.HTML(clientTemplates)
	err = fs.WalkDir(content, "static", func(file string, entry fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if entry.IsDir() {
			return nil
		}
		raw, e := content.ReadFile(file)
		if e != nil {
			return e
		}
		digest := sha256.Sum256(raw)
		kind := mime.TypeByExtension(path.Ext(file))
		if kind == "" {
			kind = http.DetectContentType(raw)
		}
		s.assets["/"+strings.TrimPrefix(file, "static/")] = asset{raw, fmt.Sprintf("\"%x\"", digest[:16]), kind}
		return nil
	})
	return s, err
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	if r.Method != "GET" && r.Method != "HEAD" {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(r.RequestURI) > 16384 {
		http.Error(w, "Request URI too long", http.StatusRequestURITooLong)
		return
	}
	if r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method != "HEAD" {
			fmt.Fprintln(w, "ok")
		}
		return
	}
	if r.URL.Path == "/readyz" {
		s.ready(w, r)
		return
	}
	requestPath := r.URL.Path
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	label, _, hasDomain := strings.Cut(strings.ToLower(host), ".")
	if hasDomain && isFormat(label) && !isAPIPath(requestPath) {
		requestPath = "/" + label + "/" + strings.TrimPrefix(requestPath, "/")
	}
	if isAPIPath(requestPath) {
		if s.options.Mode == "web" {
			http.NotFound(w, r)
			return
		}
		s.api(w, r, requestPath)
		return
	}
	if s.options.Mode == "api" {
		http.NotFound(w, r)
		return
	}
	if requestPath == "/favicon.ico" {
		requestPath = "/favicon.png"
	}
	if item, ok := s.assets[requestPath]; ok {
		w.Header().Set("Content-Type", item.kind)
		w.Header().Set("ETag", item.etag)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.ServeContent(w, r, path.Base(requestPath), time.Time{}, bytes.NewReader(item.data))
		return
	}
	page := "index"
	switch strings.TrimSuffix(requestPath, "/") {
	case "":
	case "/about":
		page = "about"
	case "/api":
		page = "api"
	case "/credits":
		page = "credits"
	default:
		if !matrixPath(requestPath) {
			http.NotFound(w, r)
			return
		}
	}
	title := "IPv6Matrix"
	if page != "index" {
		title += " | " + strings.ToUpper(page[:1]) + page[1:]
	}
	data := pageData{title, page, s.options.Demo, []navigation{{"index", "/", "matrix"}, {"about", "/about", "about"}, {"api", "/api", "api"}, {"credits", "/credits", "credits"}}, s.clientTemplates}
	var buffer bytes.Buffer
	if err := s.pages.ExecuteTemplate(&buffer, page+".gohtml", data); err != nil {
		s.options.Log.Error("page rendering failed", "error", err)
		http.Error(w, "Unable to display page", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method != "HEAD" {
		w.Write(buffer.Bytes())
	}
}

func isFormat(value string) bool {
	return value == "data" || value == "json" || value == "xml" || value == "html" || value == "csv"
}
func isAPIPath(p string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	return isFormat(first)
}
func matrixPath(p string) bool {
	parts := strings.Split(strings.Trim(strings.TrimSuffix(p, "/"), "/"), "/")
	if len(parts) == 1 {
		if parts[0] == "domain" {
			return true
		}
		if strings.HasPrefix(parts[0], "domain-") {
			_, err := BuildDomain(strings.TrimPrefix(parts[0], "domain-"), nil)
			return err == nil
		}
		if strings.HasPrefix(parts[0], "country-") {
			return len(parts[0]) == 10 && asciiLetters(parts[0][8:])
		}
		_, ok := summaries[parts[0]]
		return ok && parts[0] != "country"
	}
	if len(parts) == 2 {
		_, ok := summaries[parts[0]]
		return ok && parts[0] != "country" && strings.HasPrefix(parts[1], "country-") && len(parts[1]) == 10 && asciiLetters(parts[1][8:])
	}
	return false
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if s.options.Mode == "web" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method != "HEAD" {
			fmt.Fprintln(w, "ready")
		}
		return
	}
	if s.options.DB == nil {
		http.Error(w, "Data service unavailable", 503)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.options.DB.PingContext(ctx); err != nil {
		http.Error(w, "Data service unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method != "HEAD" {
		fmt.Fprintln(w, "ready")
	}
}

func requestQuery(p string, values url.Values) (string, Query, error) {
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/"), "/")
	if len(parts) < 2 {
		return "", Query{}, fmt.Errorf("invalid URI")
	}
	format := parts[0]
	resource := parts[1]
	if len(parts) == 2 && strings.HasPrefix(resource, "domain-") {
		q, err := BuildDomain(strings.TrimPrefix(resource, "domain-"), values)
		return format, q, err
	}
	if len(parts) == 3 && resource == "domain" && strings.HasPrefix(parts[2], "search-") {
		q, err := BuildSearch(strings.TrimPrefix(parts[2], "search-"))
		return format, q, err
	}
	if len(parts) == 2 && strings.HasPrefix(resource, "country-") {
		q, err := BuildSummary("country", "country", strings.TrimPrefix(resource, "country-"), values)
		return format, q, err
	}
	group, country := "", ""
	if len(parts) > 2 {
		if !strings.HasPrefix(parts[2], "group-") {
			return format, Query{}, fmt.Errorf("invalid URI")
		}
		group = strings.TrimPrefix(parts[2], "group-")
		if group == "" {
			return format, Query{}, fmt.Errorf("invalid grouping")
		}
	}
	if len(parts) > 3 {
		if !strings.HasPrefix(parts[3], "country-") {
			return format, Query{}, fmt.Errorf("invalid URI")
		}
		country = strings.TrimPrefix(parts[3], "country-")
		if country == "" {
			return format, Query{}, fmt.Errorf("invalid country")
		}
	}
	if len(parts) > 4 {
		return format, Query{}, fmt.Errorf("invalid URI")
	}
	q, err := BuildSummary(resource, group, country, values)
	return format, q, err
}

func (s *Server) api(w http.ResponseWriter, r *http.Request, p string) {
	w.Header().Set("Cache-Control", "no-store")
	format := strings.Split(strings.TrimPrefix(p, "/"), "/")[0]
	if format == "data" {
		w.Header().Add("Vary", "Accept")
		var ok bool
		format, ok = negotiate(r.Header.Get("Accept"))
		if !ok {
			s.apiError(w, r, "json", 406, "No acceptable data format")
			return
		}
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.apiError(w, r, format, 400, "Invalid query parameters")
		return
	}
	_, query, err := requestQuery(p, values)
	if err != nil {
		s.apiError(w, r, format, 400, err.Error())
		return
	}
	if s.options.DB == nil {
		s.apiError(w, r, format, 503, "Measurement data is temporarily unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.options.QueryTimeout)
	defer cancel()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		s.apiError(w, r, format, 503, "Measurement data is temporarily unavailable")
		return
	}
	result, err := executeQuery(ctx, s.options.DB, query, s.options.MaxRows)
	if err != nil {
		if errors.Is(err, errTooManyRows) {
			s.apiError(w, r, format, 413, "Result too large; narrow the filters")
			return
		}
		s.options.Log.Error("data query failed", "error", err)
		s.apiError(w, r, format, 503, "Measurement data is temporarily unavailable")
		return
	}
	if len(result.Rows) == 0 {
		s.apiError(w, r, format, 400, "Empty query")
		return
	}
	body, kind, err := render(format, result, query.Nest)
	if err != nil {
		s.options.Log.Error("data rendering failed", "error", err)
		s.apiError(w, r, "json", 500, "Unable to render data")
		return
	}
	w.Header().Set("Content-Type", kind)
	if r.Method != "HEAD" {
		w.Write(body)
	}
}
func (s *Server) apiError(w http.ResponseWriter, r *http.Request, format string, status int, message string) {
	body, kind, err := render(format, Result{Columns: []string{"error", "help"}, Rows: []map[string]any{{"error": message, "help": "Check /api for help using the API"}}}, nil)
	if err != nil {
		body = []byte("Unable to render data\n")
		kind = "text/plain; charset=utf-8"
		status = 500
	}
	w.Header().Set("Content-Type", kind)
	w.WriteHeader(status)
	if r.Method != "HEAD" {
		w.Write(body)
	}
}
