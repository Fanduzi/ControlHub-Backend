package opscli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	hostCollectorSource       = "controlhub-host-collector"
	defaultOSReleasePath      = "/etc/os-release"
	defaultMachineIDPath      = "/etc/machine-id"
	maxOSReleaseBytes         = 16 << 10 // 16 KiB
	maxMachineIDBytes         = 256
	defaultCollectHostTimeout = 10 * time.Second
)

// CollectHostConfig controls one execution of `controlhub collect host`.
// Pure-Go stdlib read-only host discovery: ZERO exec.Command, ZERO /etc/shadow,
// ZERO os.Environ() reads, and defaults to collectorScanResult=incomplete so
// multi-host fleets sharing one principal never omit peers ([W2-P0-2], [W2-P0-4]).
type CollectHostConfig struct {
	ServerURL   string
	TokenEnv    string
	Token       string
	Environment string
	ScanID      string
	ScanResult  model.CollectorScanResult
	Timeout     time.Duration
	DryRun      bool
	AutoConfirm bool

	HTTPClient *http.Client
	Now        func() time.Time

	// Test-only hooks for deterministic pure-Go host inspection.
	hostnameFn    func() (string, error)
	interfacesFn  func() ([]net.Interface, error)
	ifaceAddrsFn  func(net.Interface) ([]net.Addr, error)
	osReleasePath string
	machineIDPath string
}

// ParseCollectHostFlags parses and validates CLI flags for `controlhub collect host`.
func ParseCollectHostFlags(args []string, getenv func(string) string, stderr io.Writer) (CollectHostConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	defaultURL := strings.TrimSpace(getenv("CONTROLHUB_SERVER_URL"))
	if defaultURL == "" {
		defaultURL = DefaultCollectorServerURL
	}

	fs := flag.NewFlagSet("collect host", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	serverURL := fs.String("server-url", defaultURL, "ControlHub API base URL")
	tokenEnv := fs.String("token-env", DefaultCollectorTokenEnv, "Env var holding ControlHub chmp_ inventory:ingest bearer token")
	environment := fs.String("environment", "", "Target ControlHub environment ID, slug, or name")
	scanID := fs.String("scan-id", "", "Optional collector scan idempotency key (<= 255 bytes)")
	scanResultRaw := fs.String("scan-result", string(model.CollectorScanResultIncomplete), "Collector scan result: incomplete (default, multi-host safe) or complete (dedicated 1:1 principal only)")
	timeout := fs.Duration("timeout", defaultCollectHostTimeout, "HTTP request timeout")
	dryRun := fs.Bool("dry-run", false, "Inspect local host and preview without calling /admin/ingestions/confirm")
	autoConfirm := fs.Bool("auto-confirm", false, "Automatically call /admin/ingestions/confirm when preview is confirmable")

	if err := fs.Parse(args); err != nil {
		return CollectHostConfig{}, &CollectHealthUsageError{Err: err}
	}
	if fs.NArg() > 0 {
		return CollectHostConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("unexpected arguments for collect host: %s", strings.Join(fs.Args(), " ")),
		}
	}

	normalizedURL, err := normalizeCollectorServerURL(*serverURL)
	if err != nil {
		return CollectHostConfig{}, &CollectHealthUsageError{Err: err}
	}
	envName := strings.TrimSpace(*tokenEnv)
	if !envVarNamePattern.MatchString(envName) {
		return CollectHostConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--token-env must be a valid environment variable name (got %q)", envName),
		}
	}
	if *timeout <= 0 {
		return CollectHostConfig{}, &CollectHealthUsageError{Err: errors.New("--timeout must be positive")}
	}
	scanResult := model.CollectorScanResult(strings.ToLower(strings.TrimSpace(*scanResultRaw)))
	if scanResult != model.CollectorScanResultIncomplete && scanResult != model.CollectorScanResultComplete {
		return CollectHostConfig{}, &CollectHealthUsageError{
			Err: errors.New("--scan-result must be incomplete or complete"),
		}
	}
	cleanScanID := strings.TrimSpace(*scanID)
	if len(cleanScanID) > service.MaxCollectorScanIDBytes {
		return CollectHostConfig{}, &CollectHealthUsageError{
			Err: fmt.Errorf("--scan-id must not exceed %d bytes", service.MaxCollectorScanIDBytes),
		}
	}

	token := strings.TrimSpace(getenv(envName))
	if !*dryRun && token == "" {
		return CollectHostConfig{}, fmt.Errorf("collector bearer token env var %s is not set (configure a Machine Credential with inventory:ingest scope)", envName)
	}
	if !*dryRun && strings.TrimSpace(*environment) == "" {
		return CollectHostConfig{}, &CollectHealthUsageError{Err: errors.New("--environment is required")}
	}

	return CollectHostConfig{
		ServerURL:   normalizedURL,
		TokenEnv:    envName,
		Token:       token,
		Environment: strings.TrimSpace(*environment),
		ScanID:      cleanScanID,
		ScanResult:  scanResult,
		Timeout:     *timeout,
		DryRun:      *dryRun,
		AutoConfirm: *autoConfirm,
	}, nil
}

// RunCollectHost inspects the local host using pure Go stdlib calls only and
// submits one host CI row via ControlHub's multipart ingestion endpoints.
func RunCollectHost(ctx context.Context, cfg CollectHostConfig, out io.Writer) (DiscoverySubmitSummary, error) {
	scanResult := cfg.ScanResult
	if scanResult == "" {
		scanResult = model.CollectorScanResultIncomplete
	}
	summary := DiscoverySubmitSummary{
		Source:     "host",
		DryRun:     cfg.DryRun,
		ScanResult: scanResult,
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultCollectHostTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	serverURL := ""
	if strings.TrimSpace(cfg.ServerURL) != "" {
		var err error
		serverURL, err = normalizeCollectorServerURL(cfg.ServerURL)
		if err != nil {
			return summary, err
		}
	}
	if !cfg.DryRun {
		if serverURL == "" {
			return summary, errors.New("--server-url is required")
		}
		if strings.TrimSpace(cfg.Token) == "" {
			return summary, errors.New("collector bearer token is required")
		}
	}

	client := cfg.HTTPClient
	if client == nil {
		client = newControlHubCollectorClient(cfg.Timeout)
	}
	envID, err := resolveDiscoveryEnvironmentID(ctx, client, serverURL, cfg.Token, cfg.Environment, cfg.DryRun)
	if err != nil {
		return summary, err
	}
	summary.EnvironmentID = envID

	facts, err := inspectLocalHostFacts(cfg)
	if err != nil {
		return summary, err
	}

	extIDs := []model.ResourceExternalIdentifier{
		{System: "host-name", Value: boundedString(strings.ToLower(facts.Hostname), 240)},
	}
	if facts.MachineIDHash != "" {
		extIDs = append([]model.ResourceExternalIdentifier{
			{System: "host-machine-id", Value: facts.MachineIDHash},
		}, extIDs...)
	}

	row := service.IngestionRow{
		EnvironmentID:       envID,
		CIType:              model.ResourceTypeHost,
		Name:                boundedDiscoveryName(facts.Hostname, 200),
		DisplayName:         boundedString(facts.Hostname, 200),
		ExternalIdentifiers: extIDs,
		Profile: map[string]any{
			"hostname":  boundedString(facts.Hostname, 255),
			"ipAddress": boundedString(facts.PrimaryIP, 64),
			"osName":    boundedString(facts.OSName, 255),
		},
		ObservedValues: map[string]service.ObservedValueInput{
			"displayName":     {Source: hostCollectorSource, Value: boundedString(facts.Hostname, 200)},
			"lifecycleStatus": {Source: hostCollectorSource, Value: string(model.LifecycleStatusRunning)},
			"healthStatus":    {Source: hostCollectorSource, Value: string(model.HealthStatusHealthy)},
		},
	}
	rows := []service.IngestionRow{row}
	summary.Rows = rows
	summary.Discovered = 1

	scanID := strings.TrimSpace(cfg.ScanID)
	if scanID == "" {
		scanID = mintCollectorScanID("host", facts.Hostname, nowFn())
	}
	summary.ScanID = scanID

	if err := submitDiscoveryIngestion(
		ctx, client, serverURL, cfg.Token, rows, scanID, scanResult,
		cfg.DryRun, cfg.AutoConfirm, &summary,
	); err != nil {
		return summary, err
	}

	printDiscoverySummary(out, summary)
	return summary, nil
}

type localHostFacts struct {
	Hostname      string
	PrimaryIP     string
	OSName        string
	MachineIDHash string
}

func inspectLocalHostFacts(cfg CollectHostConfig) (localHostFacts, error) {
	hostnameFn := cfg.hostnameFn
	if hostnameFn == nil {
		hostnameFn = os.Hostname
	}
	hostname, err := hostnameFn()
	if err != nil {
		return localHostFacts{}, fmt.Errorf("read local hostname: %w", err)
	}
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		hostname = "unknown-host"
	}

	primaryIP := detectPrimaryHostIP(cfg.interfacesFn, cfg.ifaceAddrsFn)

	osReleasePath := cfg.osReleasePath
	if osReleasePath == "" {
		osReleasePath = defaultOSReleasePath
	}
	osName := readHostOSName(osReleasePath)
	if osName == "" {
		osName = runtime.GOOS + "/" + runtime.GOARCH
	}

	machineIDPath := cfg.machineIDPath
	if machineIDPath == "" {
		machineIDPath = defaultMachineIDPath
	}
	machineIDHash := readHashedMachineID(machineIDPath)

	return localHostFacts{
		Hostname:      hostname,
		PrimaryIP:     primaryIP,
		OSName:        osName,
		MachineIDHash: machineIDHash,
	}, nil
}

func detectPrimaryHostIP(
	interfacesFn func() ([]net.Interface, error),
	ifaceAddrsFn func(net.Interface) ([]net.Addr, error),
) string {
	if interfacesFn == nil {
		interfacesFn = net.Interfaces
	}
	if ifaceAddrsFn == nil {
		ifaceAddrsFn = func(i net.Interface) ([]net.Addr, error) { return i.Addrs() }
	}
	ifaces, err := interfacesFn()
	if err != nil {
		return ""
	}
	var bestV4, bestV6 string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifaceAddrsFn(iface)
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if !addr.IsValid() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
				continue
			}
			if addr.Is4() && bestV4 == "" {
				bestV4 = addr.String()
			} else if addr.Is6() && bestV6 == "" {
				bestV6 = addr.String()
			}
		}
	}
	if bestV4 != "" {
		return bestV4
	}
	return bestV6
}

// readHostOSName reads /etc/os-release strictly via Lstat regular-file guard
// (never following symlinks, FIFOs, or devices) bounded to 16 KiB ([W2-P0-4]).
func readHostOSName(path string) string {
	data, err := readBoundedNoSymlinkFile(path, maxOSReleaseBytes)
	if err != nil {
		return ""
	}
	var prettyName, name, versionID string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		val = stripControlChars(val)
		switch strings.TrimSpace(k) {
		case "PRETTY_NAME":
			prettyName = val
		case "NAME":
			name = val
		case "VERSION_ID":
			versionID = val
		}
	}
	if prettyName != "" {
		return boundedString(prettyName, 255)
	}
	if name != "" && versionID != "" {
		return boundedString(name+" "+versionID, 255)
	}
	return boundedString(name, 255)
}

func readHashedMachineID(path string) string {
	data, err := readBoundedNoSymlinkFile(path, maxMachineIDBytes)
	if err != nil {
		return ""
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:16])
}

func readBoundedNoSymlinkFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%q exceeds %d bytes", path, maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%q exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}

func stripControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}
