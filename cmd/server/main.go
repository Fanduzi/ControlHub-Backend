// Package main provides the ControlHub application entry point.
package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/consoleassets"
	"github.com/fan/controlhub/internal/consolebff"
	"github.com/fan/controlhub/internal/serverboot"
)

func buildHTTPHandler(apiHandler http.Handler, consoleDir string, embeddedFS fs.FS, getenv func(string) string, opts ...consolebff.Option) (http.Handler, bool, error) {
	var consoleFS fs.FS
	if consoleDir != "" {
		consoleFS = os.DirFS(consoleDir)
	} else if embeddedFS != nil {
		consoleFS = embeddedFS
	}
	if consoleFS == nil {
		return apiHandler, false, nil
	}
	info, err := fs.Stat(consoleFS, "index.html")
	if err != nil || info.IsDir() {
		return nil, false, errors.New("console assets missing index.html")
	}
	bffCfg, err := consolebff.LoadConfig(getenv)
	if err != nil {
		return nil, false, err
	}
	return consolebff.NewHandler(apiHandler, consoleFS, &bffCfg, opts...), true, nil
}

func main() {
	if handled, code := dispatchCommand(os.Args[1:], os.Stdout, os.Stderr, defaultCLIRunners(os.Getenv)); handled {
		os.Exit(code)
	}

	if err := config.LoadDotEnv(); err != nil {
		log.Fatalf("load .env: %v", err)
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	if err := config.ValidateJWTSecret(cfg.JWTSecret); err != nil {
		log.Fatalf("config: %v", err)
	}

	db, err := sql.Open("mysql", cfg.DatabaseDSN)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(2 * time.Minute)

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := db.PingContext(pingCtx); err != nil {
		pingCancel()
		log.Fatalf("database ping: %v", err)
	}
	pingCancel()

	cfg.BuildVersion = buildVersion
	deps, parts := serverboot.Build(db, cfg)
	handler, consoleHosted, err := buildHTTPHandler(
		api.NewRouter(deps),
		cfg.ConsoleDir,
		consoleassets.FS(),
		os.Getenv,
		consolebff.WithDeploymentInvestigationEnabled(deps.DeploymentService != nil),
	)
	if err != nil {
		parts.Close()
		log.Fatalf("console BFF: %v", err)
	}

	// Issue #37: SIGTERM/SIGINT begin a bounded graceful drain instead of
	// killing the process mid-query, so in-flight governed queries can finish
	// their existing query deadline and two-second Evidence Persistence Window.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	ln, err := net.Listen("tcp", cfg.HTTPAddress())
	if err != nil {
		parts.Close()
		log.Fatalf("ControlHub listen: %v", err)
	}

	if consoleHosted {
		log.Printf("ControlHub starting on %s (API + embedded Console BFF)", cfg.HTTPAddress())
	} else {
		log.Printf("ControlHub starting on %s (API-only)", cfg.HTTPAddress())
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	exitCode := runServer(srv, ln, sigCh, 0, log.Printf)
	parts.Close()
	_ = db.Close()
	os.Exit(exitCode)
}
