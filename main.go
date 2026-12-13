// gowitness-redamon captures with gowitness the web services that RedAmon finds.
//
// It reads RedAmon through its MCP server (read-only tools) and drives a
// gowitness server through its integration API. See README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/HiitCat/gowitness-redamon-integration/internal/config"
	"github.com/HiitCat/gowitness-redamon-integration/internal/gowitness"
	"github.com/HiitCat/gowitness-redamon-integration/internal/httpclient"
	"github.com/HiitCat/gowitness-redamon-integration/internal/mcp"
	"github.com/HiitCat/gowitness-redamon-integration/internal/redamon"
	"github.com/HiitCat/gowitness-redamon-integration/internal/syncer"
)

// version is set at build time: -ldflags "-X main.version=1.2.3"
var version = "0.1.0"

const name = "gowitness-redamon"

func main() {
	os.Exit(run())
}

func run() int {
	envFile := flag.String("env-file", "", "read the configuration from this file (default: .env in the working directory, if any)")
	check := flag.Bool("check", false, "check the configuration and the connections to gowitness and RedAmon, then exit")
	once := flag.Bool("once", false, "run one sync, then exit")
	showVersion := flag.Bool("version", false, "print the version, then exit")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "%s %s: captures with gowitness the web services that RedAmon finds.\n\n"+
			"Usage: %s [flags]\n\nThe configuration comes from environment variables, see .env.example.\n\nFlags:\n", name, version, name)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println(name, version)
		return 0
	}

	cfg, warnings, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: invalid configuration:\n%s\n", name, err)
		return 2
	}
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	var handler slog.Handler = slog.NewTextHandler(os.Stderr, opts)
	if cfg.LogFormat == "json" {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	}
	log := slog.New(handler)
	for _, w := range warnings {
		log.Warn(w)
	}

	agent := name + "/" + version
	redHTTP, err := httpclient.New(cfg.RedAmonTLS, 2*time.Minute)
	if err != nil {
		log.Error("REDAMON_CA_FILE", "err", err)
		return 2
	}
	gwHTTP, err := httpclient.New(cfg.GowitnessTLS, time.Minute)
	if err != nil {
		log.Error("GOWITNESS_CA_FILE", "err", err)
		return 2
	}
	gwLong, _ := httpclient.New(cfg.GowitnessTLS, 0)

	red := redamon.New(mcp.New(cfg.RedAmonURL, cfg.RedAmonToken, redHTTP, name, version))
	gw := gowitness.New(cfg.GowitnessURL, cfg.GowitnessKey, gwHTTP, gwLong, agent)
	s := syncer.New(cfg, red, gw, log, version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch {
	case *check:
		if !s.Check(ctx, os.Stdout) {
			return 1
		}
		return 0
	case *once:
		if err := s.Once(ctx); err != nil {
			log.Error("sync failed", "err", err)
			return 1
		}
		return 0
	}
	if err := s.Run(ctx); err != nil {
		log.Error("stopped", "err", err)
		return 1
	}
	return 0
}
