package opscli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/version"
)

var discoveryCollectorUserAgent = version.UserAgent("ControlHub-Discovery-Collector")

const (
	maxIngestionResponseBody = 8 << 20 // 8 MiB
)

// DiscoverySubmitSummary captures the outcome of one collector discovery run
// across preview and optional confirmation against ControlHub's multipart
// ingestion endpoints ([W2-P0-1], [W2-P0-2]).
type DiscoverySubmitSummary struct {
	Source          string
	EnvironmentID   uint64
	Discovered      int
	Truncated       bool
	ScanID          string
	ScanResult      model.CollectorScanResult
	DryRun          bool
	Previewed       bool
	Confirmed       bool
	Confirmable     bool
	Fingerprint     string
	CreatedCount    int
	UpdatedCount    int
	SkippedCount    int
	ConflictCount   int
	PartialWarnings []string
	Rows            []service.IngestionRow
}

func newControlHubCollectorClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// resolveDiscoveryEnvironmentID resolves a positive numeric environment ID
// directly (requiring only inventory:ingest) or resolves a slug/name via
// GET /environments (requiring inventory:read).
func resolveDiscoveryEnvironmentID(
	ctx context.Context,
	client *http.Client,
	serverURL, token, rawEnv string,
	dryRun bool,
) (uint64, error) {
	trimmed := strings.TrimSpace(rawEnv)
	if trimmed == "" {
		if dryRun && strings.TrimSpace(token) == "" {
			return 1, nil
		}
		return 0, errors.New("--environment is required (numeric ID, slug, or name)")
	}
	if id, err := strconv.ParseUint(trimmed, 10, 64); err == nil && id > 0 {
		return id, nil
	}
	if strings.TrimSpace(token) == "" {
		return 0, fmt.Errorf("--environment %q requires a ControlHub bearer token to resolve non-numeric slug/name (or pass numeric ID with --dry-run)", trimmed)
	}
	return resolveCollectorEnvironmentID(ctx, client, serverURL, token, trimmed)
}

func mintCollectorScanID(prefix, scope string, now time.Time) string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	cleanScope := sanitizeDiscoveryToken(scope, 48)
	if cleanScope == "" {
		cleanScope = "default"
	}
	id := fmt.Sprintf("%s:%s:%s-%s", prefix, cleanScope, now.UTC().Format("20060102T150405Z"), hex.EncodeToString(rnd[:]))
	if len(id) > service.MaxCollectorScanIDBytes {
		id = id[:service.MaxCollectorScanIDBytes]
	}
	return id
}

func sanitizeDiscoveryToken(raw string, maxLen int) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxLen))
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			if r == '-' && lastDash {
				continue
			}
			b.WriteRune(r)
			lastDash = r == '-'
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-.")
}

// submitDiscoveryIngestion submits rows to POST /admin/ingestions/preview
// (and POST /admin/ingestions/confirm when autoConfirm && !dryRun) using the
// exact multipart/form-data contract in internal/api/ingestion_handler.go.
func submitDiscoveryIngestion(
	ctx context.Context,
	client *http.Client,
	serverURL, token string,
	rows []service.IngestionRow,
	scanID string,
	scanResult model.CollectorScanResult,
	dryRun, autoConfirm bool,
	summary *DiscoverySubmitSummary,
) error {
	if rows == nil {
		rows = []service.IngestionRow{}
	}
	payload, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("marshal discovery ingestion rows: %w", err)
	}

	if dryRun && strings.TrimSpace(token) == "" {
		return nil
	}

	preview, err := postIngestionMultipart(ctx, client, serverURL+"/admin/ingestions/preview", token, payload, "", "", "")
	if err != nil {
		return fmt.Errorf("ingestion preview failed: %w", err)
	}
	summary.Previewed = true
	summary.Confirmable = preview.Confirmable
	summary.Fingerprint = preview.Fingerprint
	countPreviewRows(preview, summary)

	if dryRun || !autoConfirm {
		return nil
	}
	if !preview.Confirmable {
		return fmt.Errorf("ingestion preview has %d conflict(s); refusing to confirm", summary.ConflictCount)
	}

	confirmed, err := postIngestionMultipart(
		ctx, client, serverURL+"/admin/ingestions/confirm", token, payload,
		preview.Fingerprint, scanID, string(scanResult),
	)
	if err != nil {
		return fmt.Errorf("ingestion confirm failed: %w", err)
	}
	summary.Confirmed = true
	summary.Confirmable = confirmed.Confirmable
	summary.Fingerprint = confirmed.Fingerprint
	countPreviewRows(confirmed, summary)
	return nil
}

func countPreviewRows(preview *service.IngestionPreview, summary *DiscoverySubmitSummary) {
	summary.CreatedCount = 0
	summary.UpdatedCount = 0
	summary.SkippedCount = 0
	summary.ConflictCount = 0
	if preview == nil {
		return
	}
	for _, r := range preview.Rows {
		switch r.Action {
		case service.PreviewCreate:
			summary.CreatedCount++
		case service.PreviewConflict:
			summary.ConflictCount++
		case service.PreviewUpdate:
			if hasEffectiveIngestionDiff(r.Diff) {
				summary.UpdatedCount++
			} else {
				summary.SkippedCount++
			}
		}
	}
}

func hasEffectiveIngestionDiff(d service.IngestionDiff) bool {
	return len(d.Fields) > 0 || len(d.Profile) > 0 || len(d.Observed) > 0 ||
		len(d.Relations.Added) > 0 || len(d.Relations.Removed) > 0
}

func postIngestionMultipart(
	ctx context.Context,
	client *http.Client,
	endpoint, token string,
	jsonPayload []byte,
	fingerprint, scanID, scanResult string,
) (*service.IngestionPreview, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("format", "json"); err != nil {
		return nil, err
	}
	if fingerprint != "" {
		if err := mw.WriteField("fingerprint", fingerprint); err != nil {
			return nil, err
		}
	}
	if scanID != "" {
		if err := mw.WriteField("collectorScanId", scanID); err != nil {
			return nil, err
		}
	}
	if scanResult != "" {
		if err := mw.WriteField("collectorScanResult", scanResult); err != nil {
			return nil, err
		}
	}
	part, err := mw.CreateFormFile("file", "discovery.json")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(jsonPayload); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, errors.New("invalid ingestion request URL")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("User-Agent", discoveryCollectorUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("request error (check ControlHub connectivity and TLS)")
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxIngestionResponseBody+1))
	if err != nil {
		return nil, errors.New("failed reading ingestion response")
	}
	if len(respBody) > maxIngestionResponseBody {
		return nil, errors.New("ingestion response exceeded size limit")
	}
	if resp.StatusCode != http.StatusOK {
		var errEnv struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(respBody, &errEnv) == nil && errEnv.Error != "" {
			return nil, fmt.Errorf("HTTP %d (%s): %s", resp.StatusCode, errEnv.Error, errEnv.Message)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var preview service.IngestionPreview
	if err := json.Unmarshal(respBody, &preview); err != nil {
		return nil, fmt.Errorf("decode ingestion response: %w", err)
	}
	return &preview, nil
}

func printDiscoverySummary(w io.Writer, s DiscoverySubmitSummary) {
	if w == nil {
		return
	}
	mode := "preview"
	if s.DryRun {
		mode = "dry-run"
	} else if s.Confirmed {
		mode = "confirmed"
	}
	fmt.Fprintf(w, "collect %s (%s)\n", s.Source, mode)
	fmt.Fprintf(w, "  environmentId: %d\n", s.EnvironmentID)
	fmt.Fprintf(w, "  discovered:    %d\n", s.Discovered)
	fmt.Fprintf(w, "  scanId:        %s\n", s.ScanID)
	fmt.Fprintf(w, "  scanResult:    %s\n", s.ScanResult)
	if s.Truncated {
		fmt.Fprintln(w, "  truncated:     true (marked incomplete to preserve peer CI presence)")
	}
	if s.Previewed {
		fmt.Fprintf(w, "  created:       %d\n", s.CreatedCount)
		fmt.Fprintf(w, "  updated:       %d\n", s.UpdatedCount)
		fmt.Fprintf(w, "  skipped:       %d\n", s.SkippedCount)
		fmt.Fprintf(w, "  conflicts:     %d\n", s.ConflictCount)
		if s.Fingerprint != "" {
			fmt.Fprintf(w, "  fingerprint:   %s\n", s.Fingerprint)
		}
	}
	for _, warn := range s.PartialWarnings {
		fmt.Fprintf(w, "  warning:       %s\n", warn)
	}
}
