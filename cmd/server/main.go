// Package main provides the ControlHub application entry point.
package main

import (
	"context"
	"database/sql"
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
	"github.com/fan/controlhub/internal/serverboot"
)

func main() {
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

	deps, parts := serverboot.Build(db, cfg)

	// Issue #37: SIGTERM/SIGINT begin a bounded graceful drain instead of
	// killing the process mid-query, so in-flight governed queries can finish
	// their existing query deadline and two-second Evidence Persistence Window.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	ln, err := net.Listen("tcp", cfg.HTTPAddress())
	if err != nil {
		log.Fatalf("ControlHub listen: %v", err)
	}

	log.Printf("ControlHub starting on %s", cfg.HTTPAddress())
	srv := &http.Server{
		Handler:           api.NewRouter(deps),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	exitCode := runServer(srv, ln, sigCh, 0, log.Printf)
	parts.Close()
	_ = db.Close()
	os.Exit(exitCode)
}
