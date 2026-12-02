// Command controlhub-catalog-sync reports one committed service catalog scan.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func run() error {
	checkout := flag.String("repo", ".", "Trusted local checkout of ControlHub Backend")
	ref := flag.String("ref", "HEAD", "Git revision to resolve to one commit")
	fetchMain := flag.Bool("fetch-main", false, "Fetch the ControlHub Backend main branch before scanning")
	scanID := flag.String("scan-id", "", "Stable ID for a retry of the same scan")
	flag.Parse()
	if flag.NArg() != 0 || (*fetchMain && *ref != "HEAD") {
		return errors.New("use either --fetch-main or --ref")
	}
	origin, err := catalogOrigin(os.Getenv("CONTROLHUB_CATALOG_URL"), os.Getenv("CONTROLHUB_E2E_FIXTURE_MODE") == "1")
	if err != nil {
		return err
	}
	token := os.Getenv("CONTROLHUB_CATALOG_TOKEN")
	if !strings.HasPrefix(token, "chmp_") || len(token) > 512 || strings.ContainsAny(token, "\r\n\t ") {
		return errors.New("set CONTROLHUB_CATALOG_TOKEN to the dedicated collector credential")
	}
	if *scanID == "" {
		var id [16]byte
		rand.Read(id[:])
		*scanID = hex.EncodeToString(id[:])
	}
	if err := (model.GitServiceScan{ScanID: *scanID, Result: model.CollectorScanResultFailed}).Validate(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	scan := model.GitServiceScan{ScanID: *scanID, Result: model.CollectorScanResultFailed}
	var fetchErr error
	if *fetchMain {
		fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, fetchErr = readGit(fetchCtx, *checkout, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", model.GitServiceCatalogRepository+".git", "refs/heads/main")
		cancel()
		*ref = "FETCH_HEAD"
	}
	if fetchErr == nil {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		scan = readGitScan(readCtx, *checkout, *ref, *scanID)
		cancel()
	}
	result, err := postScan(ctx, origin, token, scan)
	if err != nil {
		return err
	}
	if result != model.CollectorScanResultComplete {
		return fmt.Errorf("catalog scan %s recorded as %s", scan.ScanID, result)
	}
	fmt.Printf("catalog scan %s recorded as complete\n", scan.ScanID)
	return nil
}

func catalogOrigin(raw string, fixture bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("set CONTROLHUB_CATALOG_URL to the ControlHub HTTPS origin")
	}
	if u.Scheme != "https" {
		ip, parseErr := netip.ParseAddr(u.Hostname())
		if !fixture || u.Scheme != "http" || parseErr != nil || !ip.IsLoopback() {
			return "", errors.New("HTTPS is required for catalog sync")
		}
	}
	return u.Scheme + "://" + u.Host, nil
}

func postScan(ctx context.Context, origin, token string, scan model.GitServiceScan) (model.CollectorScanResult, error) {
	body, err := json.Marshal(scan)
	if err != nil {
		return "", errors.New("could not encode catalog scan")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+model.GitServiceCatalogScanPath, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("could not prepare catalog scan")
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 7 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("catalog scan %s delivery unconfirmed", scan.ScanID)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("catalog scan %s refused (HTTP %d)", scan.ScanID, res.StatusCode)
	}
	var receipt struct {
		Result model.CollectorScanResult `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&receipt) == nil {
		switch receipt.Result {
		case model.CollectorScanResultComplete, model.CollectorScanResultIncomplete, model.CollectorScanResultFailed:
			return receipt.Result, nil
		}
	}
	return "", fmt.Errorf("catalog scan %s receipt unrecognized", scan.ScanID)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
