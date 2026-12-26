// zimsync keeps a folder of Kiwix ZIM archives up to date with a list.
//
// Usage:
//
//	zimsync [serve]   run: check on schedule, download what's due, serve status over HTTP
//	zimsync check     check once, print the status and exit (downloads nothing)
//	zimsync sync      check once, download what's due or missing, and exit
//	zimsync health    exit 0 if the server on ZIMSYNC_LISTEN answers (for container health checks)
//	zimsync version
//
// Settings come from the environment (defaults in brackets):
//
//	ZIMSYNC_LIST         archive list [/config/zims.txt]
//	ZIMSYNC_DIR          ZIM folder [/data]
//	ZIMSYNC_STATE        state file; "" for none [/config/state.json]
//	ZIMSYNC_LISTEN       HTTP address [:8080]
//	ZIMSYNC_CHECK_EVERY  how often to look for new releases [24h]
//	ZIMSYNC_MAX_AGE      default max-age: download a newer release once the local copy is
//	                     this old (by release month); 0 = every release, never = only on request [90d]
//	ZIMSYNC_ACQUIRE      auto: download due archives after each check; manual: only on request [auto]
//	ZIMSYNC_RESERVE      free space to leave on the disk [20GB]
//	ZIMSYNC_LIBRARY      kiwix-serve library file in ZIMSYNC_DIR; "" to not write one [library.xml]
//	ZIMSYNC_KIWIX_MANAGE kiwix-manage binary [kiwix-manage]
//	ZIMSYNC_BASE_URL     download server [https://download.kiwix.org/zim]
//	ZIMSYNC_LOG          log level: debug, info, warn, error [info]
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	_ "time/tzdata" // the base image has no zoneinfo; this makes TZ work

	"github.com/jdinthe/zimsync/internal/api"
	"github.com/jdinthe/zimsync/internal/catalog"
	"github.com/jdinthe/zimsync/internal/engine"
)

var version = "dev"

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	if err := run(cmd); err != nil {
		fmt.Fprintln(os.Stderr, "zimsync:", err)
		os.Exit(1)
	}
}

func run(cmd string) error {
	switch cmd {
	case "version", "-v", "--version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		fmt.Println("usage: zimsync [serve|check|sync|health|version]; settings: see https://github.com/jdinthe/zimsync")
		return nil
	case "health":
		return health()
	case "serve", "check", "sync":
	default:
		return fmt.Errorf("unknown command %q (serve, check, sync, health, version)", cmd)
	}

	cfg, listen, err := config()
	if err != nil {
		return err
	}
	e, err := engine.New(cfg, version)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "check":
		if err := e.Check(ctx); err != nil {
			return err
		}
		print(e.Status())
		return nil
	case "sync":
		if err := e.Check(ctx); err != nil {
			return err
		}
		err := e.Acquire(ctx, nil)
		if lerr := e.RebuildLibrary(ctx); lerr != nil {
			cfg.Logger.Error("updating library", "err", lerr)
		}
		print(e.Status())
		return err
	}

	srv := &http.Server{Addr: listen, Handler: api.Handler(e), ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	cfg.Logger.Info("zimsync started", "version", version, "listen", listen, "dir", cfg.Dir,
		"check_every", cfg.CheckEvery, "max_age", cfg.MaxAge.String(), "auto_acquire", cfg.AutoAcquire)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cfg.Logger.Error("http", "err", err)
			stop()
		}
	}()
	e.Run(ctx)
	cfg.Logger.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func config() (engine.Config, string, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(env("ZIMSYNC_LOG", "info"))); err != nil {
		return engine.Config{}, "", fmt.Errorf("ZIMSYNC_LOG: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	cfg := engine.Config{
		ListPath:    env("ZIMSYNC_LIST", "/config/zims.txt"),
		Dir:         env("ZIMSYNC_DIR", "/data"),
		StatePath:   env("ZIMSYNC_STATE", "/config/state.json"),
		BaseURL:     env("ZIMSYNC_BASE_URL", "https://download.kiwix.org/zim"),
		Library:     env("ZIMSYNC_LIBRARY", "library.xml"),
		KiwixManage: env("ZIMSYNC_KIWIX_MANAGE", "kiwix-manage"),
		UserAgent:   "zimsync/" + version + " (+https://github.com/jdinthe/zimsync)",
		Logger:      logger,
	}
	var err error
	if cfg.CheckEvery, err = catalog.ParseDuration(env("ZIMSYNC_CHECK_EVERY", "24h")); err != nil || cfg.CheckEvery < time.Minute {
		return cfg, "", fmt.Errorf("ZIMSYNC_CHECK_EVERY: want a duration of at least 1m, e.g. 24h or 7d")
	}
	if cfg.MaxAge, err = catalog.ParseMaxAge(env("ZIMSYNC_MAX_AGE", "90d")); err != nil {
		return cfg, "", fmt.Errorf("ZIMSYNC_MAX_AGE: %w", err)
	}
	switch a := env("ZIMSYNC_ACQUIRE", "auto"); a {
	case "auto":
		cfg.AutoAcquire = true
	case "manual":
	default:
		return cfg, "", fmt.Errorf("ZIMSYNC_ACQUIRE: want auto or manual, got %q", a)
	}
	if cfg.Reserve, err = catalog.ParseSize(env("ZIMSYNC_RESERVE", "20GB")); err != nil {
		return cfg, "", fmt.Errorf("ZIMSYNC_RESERVE: %w", err)
	}
	if fi, err := os.Stat(cfg.Dir); err != nil || !fi.IsDir() {
		return cfg, "", fmt.Errorf("ZIMSYNC_DIR: %s isn't a folder", cfg.Dir)
	}
	return cfg, env("ZIMSYNC_LISTEN", ":8080"), nil
}

func health() error {
	addr := env("ZIMSYNC_LISTEN", ":8080")
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", resp.Status)
	}
	return nil
}

func print(s engine.Status) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ARCHIVE\tSTATE\tLOCAL\tLATEST\tMAX AGE\tERROR")
	for _, a := range s.Archives {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", a.Base, a.State, dash(a.LocalRelease), dash(a.LatestRelease), a.MaxAge, a.Error)
	}
	w.Flush()
	m := s.Summary
	fmt.Printf("\n%d archives: %d current, %d outdated, %d due, %d missing, %d unavailable, %d unknown, %d failed\n",
		m.Archives, m.Current, m.Outdated, m.Due, m.Missing, m.Unavailable, m.Unknown, m.Failed)
	if s.CheckError != "" {
		fmt.Println("check:", s.CheckError)
	}
	if s.Library.Error != "" {
		fmt.Println("library:", s.Library.Error)
	}
	for _, f := range s.Unmanaged {
		fmt.Println("not in the list:", f)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
