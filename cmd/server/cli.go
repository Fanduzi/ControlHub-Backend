package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/consoleassets"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/version"
	"github.com/fan/controlhub/migrations"
)

// buildVersion is stamped at release build time via -ldflags "-X main.buildVersion=...".
// When left at its default "dev", resolvedBuildVersion falls back to internal/version.Tag().
var buildVersion = "dev"

type cliRunners struct {
	loadDotEnv             func() error
	getenv                 func(string) string
	runMigrate             func(ctx context.Context, rawDSN string, action opscli.MigrateAction, out io.Writer) error
	runBootstrapAdmin      func(ctx context.Context, rawDSN string, cfg opscli.BootstrapAdminConfig, out io.Writer) error
	runHealthcheck         func(ctx context.Context, targetURL string, timeout time.Duration, out io.Writer) error
	runCollectHealth       func(ctx context.Context, cfg opscli.CollectHealthConfig, out io.Writer) (opscli.CollectHealthSummary, error)
	runCollectK8s          func(ctx context.Context, cfg opscli.CollectK8sConfig, out io.Writer) (opscli.DiscoverySubmitSummary, error)
	runCollectHost         func(ctx context.Context, cfg opscli.CollectHostConfig, out io.Writer) (opscli.DiscoverySubmitSummary, error)
	runCollectCloud        func(ctx context.Context, cfg opscli.CollectCloudConfig, out io.Writer) (opscli.DiscoverySubmitSummary, error)
	runVaultRewrap         func(ctx context.Context, rawDSN string, keyring *credvault.Keyring, out io.Writer) error
	runAuditPrune          func(ctx context.Context, rawDSN string, opts opscli.AuditPruneOptions, out io.Writer) error
	runOutboxPrune         func(ctx context.Context, rawDSN string, opts opscli.AuditPruneOptions, out io.Writer) error
	runResetMFA            func(ctx context.Context, rawDSN, email string, out io.Writer) error
	runSecurityPolicyReset func(ctx context.Context, rawDSN string, out io.Writer) error
	runDoctor              func(ctx context.Context, getenv func(string) string, opts opscli.DoctorOptions, out io.Writer) (opscli.DoctorReport, error)
	runInit                func(cfg opscli.InitConfig, out io.Writer) (opscli.InitResult, error)
}

func defaultCLIRunners(getenv func(string) string) cliRunners {
	return cliRunners{
		loadDotEnv:        func() error { return config.LoadDotEnv() },
		getenv:            getenv,
		runMigrate:        executeMigrateCommand,
		runBootstrapAdmin: executeBootstrapAdminCommand,
		runHealthcheck:    executeHealthcheckCommand,
		runCollectHealth:  opscli.RunCollectHealth,
		runCollectK8s:     opscli.RunCollectK8s,
		runCollectHost:    opscli.RunCollectHost,
		runCollectCloud:   opscli.RunCollectCloud,
		runVaultRewrap: func(ctx context.Context, rawDSN string, keyring *credvault.Keyring, out io.Writer) error {
			legacySecret := ""
			if getenv != nil {
				legacySecret = getenv("JWT_SECRET")
			}
			return executeVaultRewrapCommand(ctx, rawDSN, keyring, legacySecret, out)
		},
		runAuditPrune:          executeAuditPruneCommand,
		runOutboxPrune:         executeOutboxPruneCommand,
		runResetMFA:            executeResetMFACommand,
		runSecurityPolicyReset: executeSecurityPolicyResetCommand,
		runDoctor:              executeDoctorCommand,
		runInit:                opscli.RunInit,
	}
}

// dispatchCommand inspects CLI arguments before starting the HTTP server.
// Default invocation (no args) and `serve` return handled=false so main boots
// the server directly without ever running automatic migrations.
func dispatchCommand(args []string, stdout, stderr io.Writer, runners cliRunners) (handled bool, exitCode int) {
	if len(args) == 0 {
		return false, 0
	}
	switch args[0] {
	case "serve":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "error: unexpected arguments for serve: %s\n\n", strings.Join(args[1:], " "))
			printUsage(stderr)
			return true, 2
		}
		return false, 0

	case "version", "--version", "-v":
		fmt.Fprintln(stdout, formatVersionString())
		return true, 0

	case "help", "--help", "-h":
		printUsage(stdout)
		return true, 0

	case "init":
		return dispatchInit(args[1:], stdout, stderr, runners)

	case "migrate":
		action, err := opscli.ParseMigrateAction(args[1:])
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		if err := runners.loadDotEnv(); err != nil {
			fmt.Fprintf(stderr, "error: load .env: %v\n", err)
			return true, 1
		}
		if err := runners.runMigrate(context.Background(), runners.getenv("DATABASE_DSN"), action, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "bootstrap-admin":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "error: bootstrap-admin accepts no positional arguments (configure via BOOTSTRAP_ADMIN_EMAIL and BOOTSTRAP_ADMIN_PASSWORD)\n")
			return true, 2
		}
		if err := runners.loadDotEnv(); err != nil {
			fmt.Fprintf(stderr, "error: load .env: %v\n", err)
			return true, 1
		}
		cfg, err := opscli.ResolveBootstrapAdminConfig(runners.getenv)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		if err := runners.runBootstrapAdmin(context.Background(), runners.getenv("DATABASE_DSN"), cfg, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "healthcheck":
		port := "8080"
		if runners.getenv != nil {
			if envPort := strings.TrimSpace(runners.getenv("APP_PORT")); envPort != "" {
				port = envPort
			}
		}
		fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
		fs.SetOutput(stderr)
		targetURL := fs.String("url", fmt.Sprintf("http://127.0.0.1:%s/readyz", port), "readiness endpoint URL")
		timeout := fs.Duration("timeout", 3*time.Second, "HTTP probe timeout")
		if err := fs.Parse(args[1:]); err != nil {
			return true, 2
		}
		if fs.NArg() > 0 {
			fmt.Fprintf(stderr, "error: unexpected arguments for healthcheck: %s\n", strings.Join(fs.Args(), " "))
			return true, 2
		}
		if *timeout <= 0 {
			fmt.Fprintln(stderr, "error: --timeout must be positive")
			return true, 2
		}
		hc := runners.runHealthcheck
		if hc == nil {
			hc = executeHealthcheckCommand
		}
		if err := hc(context.Background(), *targetURL, *timeout, stdout); err != nil {
			fmt.Fprintf(stderr, "unhealthy: %v\n", err)
			return true, 1
		}
		return true, 0

	case "collect":
		if len(args) < 2 {
			fmt.Fprintln(stderr, "error: usage: controlhub collect <health|k8s|host|cloud> [flags]")
			return true, 2
		}
		if runners.loadDotEnv != nil {
			if err := runners.loadDotEnv(); err != nil {
				fmt.Fprintf(stderr, "error: load .env: %v\n", err)
				return true, 1
			}
		}
		switch args[1] {
		case "health":
			cfg, err := opscli.ParseCollectHealthFlags(args[2:], runners.getenv, stderr)
			if err != nil {
				var usageErr *opscli.CollectHealthUsageError
				if errors.As(err, &usageErr) {
					fmt.Fprintf(stderr, "error: %v\n", err)
					return true, 2
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return true, 1
			}
			collector := runners.runCollectHealth
			if collector == nil {
				collector = opscli.RunCollectHealth
			}
			if _, err := collector(context.Background(), cfg, stdout); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return true, 1
			}
			return true, 0
		case "k8s":
			cfg, err := opscli.ParseCollectK8sFlags(args[2:], runners.getenv, stderr)
			if err != nil {
				var usageErr *opscli.CollectHealthUsageError
				if errors.As(err, &usageErr) {
					fmt.Fprintf(stderr, "error: %v\n", err)
					return true, 2
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return true, 1
			}
			collector := runners.runCollectK8s
			if collector == nil {
				collector = opscli.RunCollectK8s
			}
			if _, err := collector(context.Background(), cfg, stdout); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return true, 1
			}
			return true, 0
		case "host":
			cfg, err := opscli.ParseCollectHostFlags(args[2:], runners.getenv, stderr)
			if err != nil {
				var usageErr *opscli.CollectHealthUsageError
				if errors.As(err, &usageErr) {
					fmt.Fprintf(stderr, "error: %v\n", err)
					return true, 2
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return true, 1
			}
			collector := runners.runCollectHost
			if collector == nil {
				collector = opscli.RunCollectHost
			}
			if _, err := collector(context.Background(), cfg, stdout); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return true, 1
			}
			return true, 0
		case "cloud":
			return dispatchCollectCloud(args[2:], stdout, stderr, runners)
		default:
			fmt.Fprintln(stderr, "error: usage: controlhub collect <health|k8s|host|cloud> [flags]")
			return true, 2
		}

	case "vault":
		if len(args) != 2 || args[1] != "rewrap" {
			fmt.Fprintln(stderr, "error: usage: controlhub vault rewrap")
			return true, 2
		}
		if err := runners.loadDotEnv(); err != nil {
			fmt.Fprintf(stderr, "error: load .env: %v\n", err)
			return true, 1
		}
		kr, err := opscli.ResolveVaultKeyring(runners.getenv)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		defer kr.Close()
		run := runners.runVaultRewrap
		if run == nil {
			legacySecret := ""
			if runners.getenv != nil {
				legacySecret = runners.getenv("JWT_SECRET")
			}
			run = func(ctx context.Context, rawDSN string, keyring *credvault.Keyring, out io.Writer) error {
				return executeVaultRewrapCommand(ctx, rawDSN, keyring, legacySecret, out)
			}
		}
		if err := run(context.Background(), runners.getenv("DATABASE_DSN"), kr, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "audit":
		if len(args) < 2 || args[1] != "prune" {
			fmt.Fprintln(stderr, "error: usage: controlhub audit prune --before-days=90 [--batch-size=1000] [--dry-run]")
			return true, 2
		}
		opts, err := opscli.ParseAuditPruneArgs(args[2:])
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		if err := runners.loadDotEnv(); err != nil {
			fmt.Fprintf(stderr, "error: load .env: %v\n", err)
			return true, 1
		}
		run := runners.runAuditPrune
		if run == nil {
			run = executeAuditPruneCommand
		}
		if err := run(context.Background(), runners.getenv("DATABASE_DSN"), opts, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "outbox":
		if len(args) < 2 || args[1] != "prune" {
			fmt.Fprintln(stderr, "error: usage: controlhub outbox prune --before-days=30 [--batch-size=1000] [--dry-run]")
			return true, 2
		}
		opts, err := opscli.ParseAuditPruneArgs(args[2:])
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		if err := runners.loadDotEnv(); err != nil {
			fmt.Fprintf(stderr, "error: load .env: %v\n", err)
			return true, 1
		}
		run := runners.runOutboxPrune
		if run == nil {
			run = executeOutboxPruneCommand
		}
		if err := run(context.Background(), runners.getenv("DATABASE_DSN"), opts, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "reset-mfa":
		if runners.loadDotEnv != nil {
			if err := runners.loadDotEnv(); err != nil {
				fmt.Fprintf(stderr, "error: load .env: %v\n", err)
				return true, 1
			}
		}
		email, err := opscli.ParseResetMFAArgs(args[1:], runners.getenv)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		run := runners.runResetMFA
		if run == nil {
			run = executeResetMFACommand
		}
		var rawDSN string
		if runners.getenv != nil {
			rawDSN = runners.getenv("DATABASE_DSN")
		}
		if err := run(context.Background(), rawDSN, email, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "security-policy":
		if len(args) != 2 || args[1] != "reset" {
			fmt.Fprintln(stderr, "error: usage: controlhub security-policy reset")
			return true, 2
		}
		if runners.loadDotEnv != nil {
			if err := runners.loadDotEnv(); err != nil {
				fmt.Fprintf(stderr, "error: load .env: %v\n", err)
				return true, 1
			}
		}
		run := runners.runSecurityPolicyReset
		if run == nil {
			run = executeSecurityPolicyResetCommand
		}
		var rawDSN string
		if runners.getenv != nil {
			rawDSN = runners.getenv("DATABASE_DSN")
		}
		if err := run(context.Background(), rawDSN, stdout); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		return true, 0

	case "doctor":
		opts, err := opscli.ParseDoctorArgs(args[1:])
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		if runners.loadDotEnv != nil {
			if err := runners.loadDotEnv(); err != nil {
				fmt.Fprintf(stderr, "error: load .env: %v\n", err)
				return true, 1
			}
		}
		opts.EmbeddedConsole = consoleassets.FS() != nil
		run := runners.runDoctor
		if run == nil {
			run = executeDoctorCommand
		}
		report, err := run(context.Background(), runners.getenv, opts, stdout)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 1
		}
		if report.HasFailure() {
			return true, 1
		}
		return true, 0

	default:
		fmt.Fprintf(stderr, "error: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return true, 2
	}
}

func executeMigrateCommand(ctx context.Context, rawDSN string, action opscli.MigrateAction, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	return opscli.RunMigrate(ctx, db, migrations.FS, action, out)
}

func executeBootstrapAdminCommand(ctx context.Context, rawDSN string, cfg opscli.BootstrapAdminConfig, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	outcome, err := opscli.RunBootstrapAdmin(ctx, db, cfg)
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	opscli.PrintBootstrapAdminReport(out, cfg.Email, outcome)
	return nil
}

func executeHealthcheckCommand(ctx context.Context, targetURL string, timeout time.Duration, out io.Writer) error {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("invalid probe URL")
	}
	req.Header.Set("Accept", "application/json")
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("probe request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe returned HTTP %d", resp.StatusCode)
	}
	fmt.Fprintln(out, "ready")
	return nil
}

func executeVaultRewrapCommand(ctx context.Context, rawDSN string, keyring *credvault.Keyring, legacyJWTSecret string, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	res, err := opscli.RunVaultRewrapWithLegacyWebhookSecret(ctx, db, keyring, legacyJWTSecret)
	if err != nil {
		return fmt.Errorf("vault rewrap: %w", err)
	}
	opscli.PrintVaultRewrapReport(out, res)
	return nil
}

func executeAuditPruneCommand(ctx context.Context, rawDSN string, opts opscli.AuditPruneOptions, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	res, err := opscli.RunAuditPrune(ctx, db, opts, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("audit prune: %w", err)
	}
	opscli.PrintAuditPruneReport(out, res)
	return nil
}

func executeOutboxPruneCommand(ctx context.Context, rawDSN string, opts opscli.AuditPruneOptions, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	res, err := opscli.RunOutboxPrune(ctx, db, opts, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("outbox prune: %w", err)
	}
	opscli.PrintOutboxPruneReport(out, res)
	return nil
}

func executeResetMFACommand(ctx context.Context, rawDSN, email string, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	res, err := opscli.RunResetMFA(ctx, db, email)
	if err != nil {
		return fmt.Errorf("reset-mfa: %w", err)
	}
	opscli.PrintResetMFAReport(out, res)
	return nil
}

func executeSecurityPolicyResetCommand(ctx context.Context, rawDSN string, out io.Writer) error {
	dsn, err := opscli.NormalizeMySQLDSNForMigrations(rawDSN)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	res, err := opscli.RunResetSecurityPolicy(ctx, db)
	if err != nil {
		return fmt.Errorf("security-policy reset: %w", err)
	}
	opscli.PrintSecurityPolicyResetReport(out, res)
	return nil
}

func executeDoctorCommand(ctx context.Context, getenv func(string) string, opts opscli.DoctorOptions, out io.Writer) (opscli.DoctorReport, error) {
	report := opscli.RunDoctor(ctx, getenv, opts)
	if err := opscli.PrintDoctorReport(out, report, opts.JSON); err != nil {
		return report, err
	}
	return report, nil
}

func resolvedBuildVersion() string {
	if v := strings.TrimSpace(buildVersion); v != "" && v != "dev" {
		return v
	}
	return version.Tag()
}

func formatVersionString() string {
	rev := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 8 {
				rev = s.Value[:8]
				break
			}
		}
	}
	ver := resolvedBuildVersion()
	if rev != "" {
		return fmt.Sprintf("controlhub %s (%s)", ver, rev)
	}
	return fmt.Sprintf("controlhub %s", ver)
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  controlhub [serve]               Start ControlHub HTTP server (never auto-migrates)")
	fmt.Fprintln(w, "  controlhub init                  Generate 0600 CSPRNG deployment secrets & config (--mode compose|systemd|env)")
	fmt.Fprintln(w, "  controlhub migrate <action>      Run embedded SQL migrations explicitly (up | status | down-one)")
	fmt.Fprintln(w, "  controlhub bootstrap-admin       Create or reactivate admin user from BOOTSTRAP_ADMIN_* env vars")
	fmt.Fprintln(w, "  controlhub reset-mfa             Disable MFA, clear recovery codes, and revoke sessions (--email or RESET_MFA_EMAIL)")
	fmt.Fprintln(w, "  controlhub security-policy reset Reset all workspace MFA enforcement flags to false (break-glass recovery)")
	fmt.Fprintln(w, "  controlhub doctor                Run read-only preflight configuration and schema self-checks (--json)")
	fmt.Fprintln(w, "  controlhub vault rewrap          Re-encrypt managed credential secrets under the active primary vault key")
	fmt.Fprintln(w, "  controlhub audit prune           Prune aged audit_events rows (--before-days=90, --batch-size=1000, --dry-run)")
	fmt.Fprintln(w, "  controlhub outbox prune          Prune aged terminal ops_event_outbox rows (--before-days=30, --batch-size=1000, --dry-run)")
	fmt.Fprintln(w, "  controlhub healthcheck           Probe local /readyz for container healthchecks (--url, --timeout)")
	fmt.Fprintln(w, "  controlhub collect health        Probe active database instances via read-only TCP dial and report health")
	fmt.Fprintln(w, "  controlhub collect k8s           Discover non-secret Kubernetes CIs (nodes/workloads/services/ingresses) via read-only API")
	fmt.Fprintln(w, "  controlhub collect host          Discover local host CI facts via pure-Go stdlib inspection (zero exec)")
	fmt.Fprintln(w, "  controlhub collect cloud         Discover read-only AWS/Aliyun/TencentCloud CIs via pure-Go stdlib signing (zero SDK)")
	fmt.Fprintln(w, "  controlhub version               Print binary version")
	fmt.Fprintln(w, "  controlhub help                  Show this help message")
}
