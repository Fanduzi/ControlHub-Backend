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
	_ "time/tzdata"

	_ "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/consoleassets"
	"github.com/fan/controlhub/internal/consolebff"
	"github.com/fan/controlhub/internal/oidc"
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

func buildOIDCOption(getenv func(string) string, issuer consolebff.OIDCSessionIssuer, auditor consolebff.OIDCAuthAuditor, teamSyncers ...consolebff.OIDCTeamSyncer) (consolebff.Option, bool, error) {
	consoleOrigin := getenv("CONTROLHUB_BFF_CONSOLE_ORIGIN")
	oidcCfg, err := oidc.ParseConfig(getenv, consoleOrigin)
	if err != nil {
		return nil, false, err
	}
	if oidcCfg == nil {
		return nil, false, nil
	}
	var syncer consolebff.OIDCRoleSyncer
	if s, ok := issuer.(consolebff.OIDCRoleSyncer); ok {
		syncer = s
	}
	var teamSyncer consolebff.OIDCTeamSyncer
	if len(teamSyncers) > 0 {
		teamSyncer = teamSyncers[0]
	}
	return consolebff.WithOIDCAndGroupSync(
		oidc.NewClient(*oidcCfg),
		issuer,
		auditor,
		oidcCfg.RoleMapping(),
		syncer,
		oidcCfg.TeamMapping(),
		teamSyncer,
	), true, nil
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

	dsn, err := config.NormalizeControlPlaneDSN(cfg.DatabaseDSN)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	db, err := sql.Open("mysql", dsn)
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
	bffOpts := []consolebff.Option{
		consolebff.WithDeploymentInvestigationEnabled(deps.DeploymentService != nil),
	}
	var teamSyncer consolebff.OIDCTeamSyncer
	if ts, ok := deps.TeamService.(consolebff.OIDCTeamSyncer); ok {
		teamSyncer = ts
	}
	oidcOpt, oidcEnabled, err := buildOIDCOption(os.Getenv, deps.AuthService, deps.AuthAuditEmitter, teamSyncer)
	if err != nil {
		parts.Close()
		log.Fatalf("oidc config: %v", err)
	}
	if oidcOpt != nil {
		bffOpts = append(bffOpts, oidcOpt)
	}
	handler, consoleHosted, err := buildHTTPHandler(
		api.NewRouter(deps),
		cfg.ConsoleDir,
		consoleassets.FS(),
		os.Getenv,
		bffOpts...,
	)
	if err != nil {
		parts.Close()
		log.Fatalf("console BFF: %v", err)
	}
	if oidcEnabled && !consoleHosted {
		parts.Close()
		log.Fatalf("oidc config: CONTROLHUB_OIDC_ISSUER requires embedded Console BFF hosting")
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
