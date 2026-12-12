package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

type fakeComplianceRepo struct {
	facts     CompliancePostureFacts
	tabular   map[string]ComplianceTabularArtifact
	recordErr error
	recorded  []model.ComplianceEvidenceExportRecord
}

func (f *fakeComplianceRepo) CollectPostureFacts(_ context.Context, _, _ time.Time, _, _ string) (CompliancePostureFacts, error) {
	return f.facts, nil
}

func (f *fakeComplianceRepo) ListEvidenceExports(_ context.Context, _, _ int) ([]model.ComplianceEvidenceExportRecord, int, error) {
	return f.recorded, len(f.recorded), nil
}

func (f *fakeComplianceRepo) RecordEvidenceExportWithAudit(_ context.Context, rec model.ComplianceEvidenceExportRecord) (model.ComplianceEvidenceExportRecord, error) {
	if f.recordErr != nil {
		return model.ComplianceEvidenceExportRecord{}, f.recordErr
	}
	rec.ID = uint64(len(f.recorded) + 1)
	f.recorded = append(f.recorded, rec)
	return rec, nil
}

func (f *fakeComplianceRepo) ExportTabularArtifact(_ context.Context, artifact string, _, _ time.Time, maxRows int) (ComplianceTabularArtifact, error) {
	tab := f.tabular[artifact]
	if len(tab.Header) == 0 {
		tab.Header = []string{"id", "value"}
	}
	rows := tab.Rows
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	return ComplianceTabularArtifact{Header: tab.Header, Rows: rows, TotalMatched: tab.TotalMatched}, nil
}

type fixedComplianceClock struct{ now time.Time }

func (c fixedComplianceClock) Now() time.Time { return c.now }

func TestComplianceService_HonestZeroDenominatorAndGlobalAdminBoundary(t *testing.T) {
	kr, _ := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes), nil)
	repo := &fakeComplianceRepo{
		facts: CompliancePostureFacts{
			// All zero denominators -> must emit insufficient_data, never fake pass!
			VaultTables: []model.VaultTableSecretInventory{
				{Table: "query_credential_secrets", TotalCount: 0, PrimaryCount: 0, LegacyCount: 0},
			},
		},
	}
	svc := NewComplianceService(repo, kr, func() int64 { return 0 }, func() int64 { return 0 }, fixedComplianceClock{
		now: time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC),
	})

	// Reject non-admin and restricted-scope admin (defense in depth).
	for _, badActor := range []AuthenticatedUser{
		{ID: 7, Role: "editor", AccessScope: model.UnrestrictedAccessScope()},
		{ID: 8, Role: "viewer", AccessScope: model.UnrestrictedAccessScope()},
		{ID: 1, Role: "admin", AccessScope: model.AccessScope{Unrestricted: false, TeamIDs: []uint64{1}}},
	} {
		if _, err := svc.GetPosture(context.Background(), badActor, "30d"); !errors.Is(err, ErrQueryCredentialForbidden) {
			t.Fatalf("actor %+v expected ErrQueryCredentialForbidden, got %v", badActor, err)
		}
	}

	globalAdmin := AuthenticatedUser{ID: 1, Role: "admin", AccessScope: model.UnrestrictedAccessScope()}
	posture, err := svc.GetPosture(context.Background(), globalAdmin, "30d")
	if err != nil {
		t.Fatalf("GetPosture: %v", err)
	}
	if len(posture.Controls) != 10 || posture.Summary.Total != 10 {
		t.Fatalf("expected 10 controls, got %d (summary=%+v)", len(posture.Controls), posture.Summary)
	}
	if posture.Summary.InsufficientData != 9 || posture.Summary.Passed != 1 {
		t.Fatalf("expected 9 insufficient_data controls and 1 vault pass on empty DB, got %+v", posture.Summary)
	}
	if !strings.Contains(strings.ToLower(posture.AttestationNote), "not an external") {
		t.Fatalf("attestationNote must disclaim external auditor attestation: %q", posture.AttestationNote)
	}
}

func TestComplianceService_DeterministicZIP_FormulaNeutralization_SizeCap_And_FailClosed(t *testing.T) {
	kr, _ := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes), nil)
	now := time.Date(2026, 12, 11, 18, 30, 4, 0, time.UTC)
	repo := &fakeComplianceRepo{
		tabular: map[string]ComplianceTabularArtifact{
			model.ComplianceArtifactAuditEvents: {
				Header:       []string{"id", "event_type", "changes_json"},
				Rows:         [][]string{{"1", "=CMD|' /C calc'!A0", "  +SUM(A1:A2)"}, {"2", "@evil", "-1+1"}},
				TotalMatched: 5, // larger than exported 2 -> truncated: true
			},
		},
	}
	svc := NewComplianceService(repo, kr, nil, nil, fixedComplianceClock{now: now})
	svc.exportKeyGen = func(time.Time) string { return "CEP-20261211-fixed0000001" }

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessScope: model.UnrestrictedAccessScope()}
	from := now.AddDate(0, 0, -7)
	req := model.ComplianceEvidencePackRequest{
		From:               &from,
		To:                 &now,
		Artifacts:          []string{model.ComplianceArtifactAuditEvents, model.ComplianceArtifactPostureSummary},
		MaxRowsPerArtifact: 2,
	}

	out1, err := svc.ExportEvidencePack(context.Background(), admin, req)
	if err != nil {
		t.Fatalf("ExportEvidencePack #1: %v", err)
	}
	out2, err := svc.ExportEvidencePack(context.Background(), admin, req)
	if err != nil {
		t.Fatalf("ExportEvidencePack #2: %v", err)
	}

	// Byte-for-byte deterministic ZIP & SHA-256 verification.
	if !bytes.Equal(out1.ZipBytes, out2.ZipBytes) || out1.Record.ArchiveSHA256 != out2.Record.ArchiveSHA256 {
		t.Fatal("expected byte-for-byte identical ZIP archives for identical inputs")
	}
	sum := sha256.Sum256(out1.ZipBytes)
	if hex.EncodeToString(sum[:]) != out1.Record.ArchiveSHA256 {
		t.Fatalf("archiveSha256 mismatch: got %s, computed %s", out1.Record.ArchiveSHA256, hex.EncodeToString(sum[:]))
	}
	if !out1.Record.Truncated {
		t.Fatal("expected truncated=true when totalMatched > exported rows")
	}

	// Inspect ZIP contents: formula neutralization + manifest SHA-256 verification.
	zr, err := zip.NewReader(bytes.NewReader(out1.ZipBytes), int64(len(out1.ZipBytes)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	entries := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		entries[f.Name] = raw
	}
	csvBody := string(entries["artifacts/02_audit_events.csv"])
	for _, want := range []string{"'=CMD", "'  +SUM", "'@evil", "'-1+1"} {
		if !strings.Contains(csvBody, want) {
			t.Fatalf("CSV missing neutralized formula cell %q:\n%s", want, csvBody)
		}
	}
	var manifest model.ComplianceEvidenceManifest
	if err := json.Unmarshal(entries["manifest.json"], &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	for _, mf := range manifest.Files {
		raw, ok := entries[mf.Path]
		if !ok {
			t.Fatalf("manifest references missing entry %s", mf.Path)
		}
		fSum := sha256.Sum256(raw)
		if hex.EncodeToString(fSum[:]) != mf.SHA256 {
			t.Fatalf("file %s sha256 mismatch", mf.Path)
		}
	}

	// 91-day window MUST be rejected.
	tooOld := now.AddDate(0, 0, -91)
	if _, err := svc.ExportEvidencePack(context.Background(), admin, model.ComplianceEvidencePackRequest{From: &tooOld, To: &now}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("91-day window expected ErrValidationFailed, got %v", err)
	}

	// Archive exceeding cap MUST return ErrComplianceExportTooLarge (413).
	svc.WithMaxArchiveBytes(100)
	if _, err := svc.ExportEvidencePack(context.Background(), admin, req); !errors.Is(err, ErrComplianceExportTooLarge) {
		t.Fatalf("oversized archive expected ErrComplianceExportTooLarge, got %v", err)
	}
	svc.WithMaxArchiveBytes(model.MaxComplianceExportArchiveBytes)

	// Fail-closed: if ledger/audit write fails, ZERO bytes returned!
	repo.recordErr = errors.New("audit write failure")
	if out, err := svc.ExportEvidencePack(context.Background(), admin, req); err == nil || len(out.ZipBytes) != 0 {
		t.Fatalf("expected fail-closed refusal when ledger write fails, got err=%v bytes=%d", err, len(out.ZipBytes))
	}
}

func TestBuildComplianceEvidencePackZIP_InlineBoundedWriterAbort(t *testing.T) {
	// Build a single incompressible 256 KiB payload and enforce a 4 KiB cap;
	// boundedArchiveWriter must abort inline before buffering the full entry.
	payload := make([]byte, 256*1024)
	var x uint32 = 0x12345678
	for i := range payload {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		payload[i] = byte(x)
	}
	now := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
	_, _, _, _, err := BuildComplianceEvidencePackZIP(
		"cexp_inline_abort",
		now,
		now.Add(-24*time.Hour),
		now,
		1,
		"env",
		[]ComplianceArtifactPayload{
			{Path: "artifacts/02_audit_events.csv", Content: payload, RowCount: 1, TotalMatched: 1},
		},
		4096,
	)
	if !errors.Is(err, ErrComplianceExportTooLarge) {
		t.Fatalf("expected ErrComplianceExportTooLarge, got %v", err)
	}
}

func TestComplianceService_MetricsExcludeClientValidationErrors(t *testing.T) {
	kr, _ := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x33}, credvault.KeySizeBytes), nil)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	repo := &fakeComplianceRepo{
		tabular: map[string]ComplianceTabularArtifact{
			model.ComplianceArtifactAuditEvents: {
				Header:       []string{"id", "event_type"},
				Rows:         [][]string{{"1", "auth.login"}},
				TotalMatched: 1,
			},
		},
	}

	var events []string
	svc := NewComplianceService(repo, kr, nil, nil, fixedComplianceClock{now: now}).
		WithMetricsObserver(func(result string) {
			events = append(events, result)
		})

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessScope: model.UnrestrictedAccessScope()}
	editor := AuthenticatedUser{ID: 2, Role: "editor", AccessScope: model.UnrestrictedAccessScope()}

	// 1. Forbidden non-admin & client-side 400 validation errors must NOT emit "failed".
	if _, err := svc.ExportEvidencePack(context.Background(), editor, model.ComplianceEvidencePackRequest{}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("expected ErrQueryCredentialForbidden, got %v", err)
	}
	tooOld := now.AddDate(0, 0, -91)
	if _, err := svc.ExportEvidencePack(context.Background(), admin, model.ComplianceEvidencePackRequest{From: &tooOld, To: &now}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("91-day window expected ErrValidationFailed, got %v", err)
	}
	afterNow := now.Add(time.Hour)
	if _, err := svc.ExportEvidencePack(context.Background(), admin, model.ComplianceEvidencePackRequest{From: &afterNow, To: &now}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("inverted range expected ErrValidationFailed, got %v", err)
	}
	if _, err := svc.ExportEvidencePack(context.Background(), admin, model.ComplianceEvidencePackRequest{Artifacts: []string{"nonexistent_artifact"}}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("unknown artifact expected ErrValidationFailed, got %v", err)
	}
	if _, err := svc.ExportEvidencePack(context.Background(), admin, model.ComplianceEvidencePackRequest{MaxRowsPerArtifact: model.MaxComplianceExportMaxRows + 1}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("oversized maxRows expected ErrValidationFailed, got %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("validation/auth errors must NOT record compliance export metrics, got %v", events)
	}

	// 2. Valid non-truncated export emits "succeeded".
	from := now.AddDate(0, 0, -7)
	validReq := model.ComplianceEvidencePackRequest{
		From:      &from,
		To:        &now,
		Artifacts: []string{model.ComplianceArtifactAuditEvents},
	}
	if _, err := svc.ExportEvidencePack(context.Background(), admin, validReq); err != nil {
		t.Fatalf("valid export: %v", err)
	}

	// 3. 413 ErrComplianceExportTooLarge DOES emit "failed".
	svc.WithMaxArchiveBytes(16)
	if _, err := svc.ExportEvidencePack(context.Background(), admin, validReq); !errors.Is(err, ErrComplianceExportTooLarge) {
		t.Fatalf("expected ErrComplianceExportTooLarge, got %v", err)
	}
	svc.WithMaxArchiveBytes(model.MaxComplianceExportArchiveBytes)

	// 4. Ledger write DB error DOES emit "failed".
	repo.recordErr = errors.New("ledger write failed")
	if _, err := svc.ExportEvidencePack(context.Background(), admin, validReq); err == nil {
		t.Fatal("expected ledger write error")
	}

	want := []string{"succeeded", "failed", "failed"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events[%d] = %q, want %q (all=%v)", i, events[i], want[i], events)
		}
	}
}
