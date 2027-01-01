package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/ddlrunner"
	"github.com/fan/controlhub/internal/version"
)

var runnerVersion = version.Tag()

func main() {
	var (
		controlHubURL         string
		token                 string
		imageDigest           string
		ghOstBinary           string
		binlogvizBinary       string
		mysqlBinary           string
		pgRepackBinary        string
		workDir               string
		sslCAFile             string
		pollInterval          time.Duration
		heartbeatInterval     time.Duration
		leaseRenewInterval    time.Duration
		allowInsecureLocalDev bool
		showVersion           bool
	)

	flag.StringVar(&controlHubURL, "controlhub-url", envOrDefault("CONTROLHUB_URL", ""), "ControlHub HTTPS base URL (e.g. https://controlhub.example.com)")
	flag.StringVar(&token, "token", envOrDefault("CONTROLHUB_DDL_RUNNER_TOKEN", ""), "Runner bearer token (chdr_<64-hex>; prefer CONTROLHUB_DDL_RUNNER_TOKEN env)")
	flag.StringVar(&imageDigest, "image-digest", envOrDefault("CONTROLHUB_DDL_RUNNER_IMAGE_DIGEST", ""), "Pinned container image digest presented via X-ControlHub-Runner-Image-Digest")
	flag.StringVar(&ghOstBinary, "gh-ost-binary", envOrDefault("CONTROLHUB_GHOST_BINARY", "gh-ost"), "Path to gh-ost v1.1.11 binary")
	flag.StringVar(&binlogvizBinary, "binlogviz-binary", envOrDefault("CONTROLHUB_BINLOGVIZ_BINARY", "binlogviz"), "Path to binlogviz binary")
	flag.StringVar(&mysqlBinary, "mysql-binary", envOrDefault("CONTROLHUB_MYSQL_BINARY", "mysql"), "Path to stock mysql client binary")
	flag.StringVar(&pgRepackBinary, "pg-repack-binary", envOrDefault("CONTROLHUB_PG_REPACK_BINARY", "pg_repack"), "Path to pg_repack binary")
	flag.StringVar(&workDir, "work-dir", envOrDefault("CONTROLHUB_DDL_RUNNER_WORK_DIR", ""), "Private 0700 working directory for per-job flag/socket/config files")
	flag.StringVar(&sslCAFile, "ssl-ca", envOrDefault("CONTROLHUB_DDL_RUNNER_SSL_CA", ""), "Optional CA PEM file path for verified TLS connections to MySQL")
	flag.DurationVar(&pollInterval, "poll-interval", 3*time.Second, "Claim polling interval")
	flag.DurationVar(&heartbeatInterval, "heartbeat-interval", 25*time.Second, "Heartbeat interval")
	flag.DurationVar(&leaseRenewInterval, "lease-renew-interval", 20*time.Second, "Active job lease renewal interval")
	flag.BoolVar(&allowInsecureLocalDev, "allow-insecure-local-dev", false, "Allow plain HTTP ControlHub URLs for local development/testing ONLY")
	flag.BoolVar(&showVersion, "version", false, "Print runner version and exit")
	flag.Parse()

	if showVersion {
		fmt.Println("controlhub-ddl-runner", runnerVersion)
		return
	}

	logger := log.New(os.Stdout, "[controlhub-ddl-runner] ", log.LstdFlags|log.LUTC)
	client, err := ddlrunner.NewClient(ddlrunner.ClientConfig{
		BaseURL:               controlHubURL,
		Token:                 token,
		ImageDigest:           imageDigest,
		AllowInsecureLocalDev: allowInsecureLocalDev,
	})
	if err != nil {
		logger.Fatalf("invalid configuration: %v", err)
	}

	runner := ddlrunner.NewRunner(client, ddlrunner.RunnerConfig{
		RunnerVersion:         runnerVersion,
		ImageDigest:           imageDigest,
		GhOstBinary:           ghOstBinary,
		BinlogvizBinary:       binlogvizBinary,
		MySQLBinary:           mysqlBinary,
		PGRepackBinary:        pgRepackBinary,
		WorkDir:               workDir,
		SSLCAFile:             sslCAFile,
		PollInterval:          pollInterval,
		HeartbeatInterval:     heartbeatInterval,
		LeaseRenewInterval:    leaseRenewInterval,
		AllowInsecureLocalDev: allowInsecureLocalDev,
		Logger:                logger,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	logger.Printf("starting pull-mode ddl-runner (%s)", runnerVersion)
	if err := runner.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Fatalf("ddl-runner exited with error: %v", err)
	}
	logger.Printf("ddl-runner stopped cleanly")
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
