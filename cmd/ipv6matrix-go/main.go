package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/stevekennedyuk/ipv6matrix-go/internal/crawler"
)

var version = "dev"

func buildVersion() string {
	revision := ""
	modified := false
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
	}
	if revision == "" {
		return version
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	suffix := ""
	if modified {
		suffix = ".dirty"
	}
	return version + "+" + revision + suffix
}

func main() {
	config := flag.String("config", "config.json", "JSON configuration file")
	exportOnly := flag.Bool("export-only", false, "export an existing completed state without network probes")
	check := flag.Bool("check", false, "validate configuration and local resources without crawling")
	showVersion := flag.Bool("version", false, "print build version")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildVersion())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *config, *exportOnly, *check); err != nil {
		slog.Error("crawler stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path string, exportOnly, check bool) error {
	c, err := crawler.LoadConfig(path)
	if err != nil {
		return err
	}
	if !exportOnly {
		if c.Has("path") {
			if _, err = exec.LookPath(c.MTRPacket); err != nil {
				return fmt.Errorf("path metric requires mtr-packet: %w", err)
			}
		}
		if c.Has("ip6Type") {
			if _, err = crawler.LoadPrefixes(c.PrefixFile); err != nil {
				return err
			}
		}
		geo, e := crawler.OpenGeo(c)
		if e != nil {
			return e
		}
		if geo != nil {
			if err = geo.Close(); err != nil {
				return err
			}
		}
	}
	if check {
		slog.Info("configuration and local measurement resources are valid")
		return nil
	}
	store, err := crawler.OpenStore(c.StateDB)
	if err != nil {
		return err
	}
	defer store.Close()
	var crawl crawler.Run
	if exportOnly {
		crawl, err = store.Run(ctx)
	} else {
		crawl, err = store.Prepare(ctx, c)
	}
	if err != nil {
		return err
	}
	slog.Info("crawl opened", "run_id", crawl.ID, "state", c.StateDB)
	if !exportOnly {
		resolver, e := crawler.NewResolver(c)
		if e != nil {
			return e
		}
		var prefixes *crawler.PrefixDB
		if c.Has("ip6Type") {
			prefixes, err = crawler.LoadPrefixes(c.PrefixFile)
			if err != nil {
				return err
			}
		}
		geo, e := crawler.OpenGeo(c)
		if e != nil {
			return e
		}
		defer geo.Close()
		runner := crawler.Runner{Store: store, Config: c, Discovery: &crawler.Discovery{Config: c, Resolver: resolver, Prefixes: prefixes}, Measurer: &crawler.NetworkMeasurer{Config: c, Resolver: resolver, Geo: geo}}
		if err = runner.Collect(ctx); err != nil {
			return err
		}
	}
	mysqlDB, err := crawler.OpenMySQL(ctx, c.MySQLDSNEnv)
	if err != nil {
		return err
	}
	if mysqlDB != nil {
		defer mysqlDB.Close()
	}
	if err = crawler.Export(ctx, store, crawl, c.OutputDir, mysqlDB, buildVersion()); err != nil {
		return err
	}
	slog.Info("crawl exported", "run_id", crawl.ID, "output", c.OutputDir)
	return ctx.Err()
}
