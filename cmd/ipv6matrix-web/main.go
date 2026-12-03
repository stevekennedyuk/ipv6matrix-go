package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/stevekennedyuk/ipv6matrix-go/internal/web"
)

var version = "dev"

func main() {
	listen := flag.String("listen", "127.0.0.1:3000", "HTTP listen address")
	dsnEnv := flag.String("mysql-dsn-env", "IPV6MATRIX_MYSQL_DSN", "environment variable containing the MySQL DSN")
	demo := flag.Bool("demo", false, "use labelled, illustrative demo data")
	mode := flag.String("mode", "all", "all, api or web")
	timeout := flag.Duration("query-timeout", 10*time.Second, "database query timeout")
	maxRows := flag.Int("max-rows", 100000, "maximum rows in a data response")
	showVersion := flag.Bool("version", false, "print build version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *listen, *dsnEnv, *mode, *demo, *timeout, *maxRows); err != nil {
		slog.Error("webserver stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, listen, dsnEnv, mode string, demo bool, queryTimeout time.Duration, maxRows int) error {
	if queryTimeout <= 0 || maxRows < 1 {
		return fmt.Errorf("query-timeout and max-rows must be positive")
	}
	var db *sql.DB
	var err error
	if demo {
		db, err = web.OpenDemo()
	} else {
		db, err = web.OpenDatabase(dsnEnv)
	}
	if err != nil {
		return err
	}
	if db != nil {
		defer db.Close()
	}
	handler, err := web.New(web.Options{DB: db, Demo: demo, QueryTimeout: queryTimeout, MaxRows: maxRows, Mode: mode})
	if err != nil {
		return err
	}
	server := &http.Server{Addr: listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: queryTimeout + 15*time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	slog.Info("webserver listening", "address", listener.Addr().String(), "demo", demo, "mode", mode)
	select {
	case err = <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}
