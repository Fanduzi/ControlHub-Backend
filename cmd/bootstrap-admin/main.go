// Package main is the explicit operator-invoked bootstrap-admin command.
package main

import (
	"context"
	"database/sql"
	"io"
	"log"
	"os"
	"strings"

	_ "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/opscli"
)

type bootstrapConfig struct {
	email    string
	password string
}

type bootstrapOutcome = opscli.BootstrapAdminOutcome

const (
	outcomeCreated     = opscli.OutcomeCreated
	outcomeReactivated = opscli.OutcomeReactivated
)

func main() {
	if err := config.LoadDotEnv(); err != nil {
		log.Fatalf("load .env: %v", err)
	}

	cfg, err := resolveBootstrapConfig()
	if err != nil {
		log.Fatalf("%v", err)
	}

	dsn := strings.TrimSpace(os.Getenv("DATABASE_DSN"))
	if dsn == "" {
		log.Fatal("DATABASE_DSN is not set (set it in .env or export it)")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		log.Fatalf("open controlhub db: %v", err)
	}
	defer db.Close()

	outcome, err := runBootstrap(context.Background(), db, cfg)
	if err != nil {
		log.Fatalf("bootstrap admin: %v", err)
	}
	printReport(os.Stdout, cfg.email, outcome)
}

func resolveBootstrapConfig() (bootstrapConfig, error) {
	cfg, err := opscli.ResolveBootstrapAdminConfig(os.Getenv)
	if err != nil {
		return bootstrapConfig{}, err
	}
	return bootstrapConfig{email: cfg.Email, password: cfg.Password}, nil
}

func hashPassword(password string) string {
	return opscli.HashBootstrapPassword(password)
}

func runBootstrap(ctx context.Context, db *sql.DB, cfg bootstrapConfig) (bootstrapOutcome, error) {
	return opscli.RunBootstrapAdmin(ctx, db, opscli.BootstrapAdminConfig{
		Email:    cfg.email,
		Password: cfg.password,
	})
}

func printReport(w io.Writer, email string, outcome bootstrapOutcome) {
	opscli.PrintBootstrapAdminReport(w, email, outcome)
}
