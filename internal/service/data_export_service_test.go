package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

type stubDataExportClock struct{ now time.Time }

func (c *stubDataExportClock) Now() time.Time { return c.now }

type fakeDataExportStepUp struct {
	wantCode string
	enrolled bool
	calls    int
}

func (f *fakeDataExportStepUp) VerifyStepUpTOTP(_ context.Context, _ uint64, code string) (string, error) {
	f.calls++
	if !f.enrolled {
		return "", ErrMFAEnrollmentRequired
	}
	if strings.TrimSpace(code) == "" {
		return "", ErrDBRemediationStepUpRequired
	}
	if code != f.wantCode {
		return "", ErrInvalidMFACode
	}
	return "totp:verified", nil
}

func (f *fakeDataExportStepUp) IsUserMFAEnabled(_ context.Context, _ uint64) (bool, error) {
	return f.enrolled, nil
}

type fakeDataExportRunner struct {
	preflightRes DataExportPreflightResult
	preflightErr error
	execRes      DataExportExecutionResult
	execErr      error
}

func (f *fakeDataExportRunner) Preflight(_ context.Context, _ DataExportPreflightInput) (DataExportPreflightResult, error) {
	if f.preflightErr != nil {
		return DataExportPreflightResult{}, f.preflightErr
	}
	return f.preflightRes, nil
}

func (f *fakeDataExportRunner) Execute(_ context.Context, _ model.DataExportTicket, _ time.Time) (DataExportExecutionResult, error) {
	if f.execErr != nil {
		return DataExportExecutionResult{}, f.execErr
	}
	return f.execRes, nil
}

type memDataExportRepo struct {
	nextID            uint64
	tickets           map[uint64]model.DataExportTicket
	artifacts         map[uint64][]byte
	artSHA            map[uint64]string
	lease             map[uint64]string
	lastApproveStepUp bool
	promoteOnGetByID  map[uint64]string
}

func newMemDataExportRepo() *memDataExportRepo {
	return &memDataExportRepo{
		nextID:    1,
		tickets:   map[uint64]model.DataExportTicket{},
		artifacts: map[uint64][]byte{},
		artSHA:    map[uint64]string{},
		lease:     map[uint64]string{},
	}
}

func (m *memDataExportRepo) CreateWithAudit(_ context.Context, rec DataExportCreateRecord, now time.Time) (model.DataExportTicket, error) {
	id := m.nextID
	m.nextID++
	t := model.DataExportTicket{
		ID: id, TargetResourceID: rec.TargetResourceID, TargetDisplayName: "Orders DB",
		TargetEnvironment: "production", TargetTier: model.EnvironmentTierProduction,
		Engine: rec.Engine, DatabaseName: rec.DatabaseName, SchemaName: rec.SchemaName,
		Statement: rec.Statement, StatementSHA256: rec.StatementSHA256, StatementPreview: rec.StatementPreview,
		SpecSHA256: rec.SpecSHA256, Format: rec.Format, MaxRows: rec.MaxRows, MaskingMode: rec.MaskingMode,
		TTLHours: rec.TTLHours, MaxDownloads: rec.MaxDownloads, Reason: rec.Reason,
		Status: model.DataExportStatusPendingApproval, ProjectedColumns: rec.ProjectedColumns,
		MaskedColumns: rec.MaskedColumns, RequesterUserID: rec.RequesterUserID, Version: 1,
		CreatedAt: now, UpdatedAt: now,
	}
	m.tickets[id] = t
	return t, nil
}

func (m *memDataExportRepo) List(_ context.Context, _ model.DataExportListQuery, _ uint64, excludeProd bool) ([]model.DataExportTicket, int, error) {
	out := make([]model.DataExportTicket, 0, len(m.tickets))
	for _, t := range m.tickets {
		if excludeProd && t.TargetTier == model.EnvironmentTierProduction {
			continue
		}
		out = append(out, t)
	}
	return out, len(out), nil
}

func (m *memDataExportRepo) GetByID(_ context.Context, id uint64) (model.DataExportTicket, error) {
	t, ok := m.tickets[id]
	if !ok {
		return model.DataExportTicket{}, ErrDataExportNotFound
	}
	if nextTier, promote := m.promoteOnGetByID[id]; promote {
		updated := t
		updated.TargetTier = nextTier
		updated.TargetEnvironment = nextTier
		m.tickets[id] = updated
		delete(m.promoteOnGetByID, id)
	}
	return t, nil
}

func (m *memDataExportRepo) ApproveWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, expectedSpec, note string, stepUpVerified bool, now time.Time) (model.DataExportTicket, error) {
	m.lastApproveStepUp = stepUpVerified
	t, ok := m.tickets[id]
	if !ok {
		return model.DataExportTicket{}, ErrDataExportNotFound
	}
	tier := t.TargetTier
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	if isProductionOrUnknownTier(nil, t.TargetTier) && !stepUpVerified {
		return model.DataExportTicket{}, ErrDataExportStepUpRequired
	}
	if t.SpecSHA256 != expectedSpec || t.Status != model.DataExportStatusPendingApproval {
		return model.DataExportTicket{}, ErrDataExportConflict
	}
	t.Status = model.DataExportStatusApproved
	rev := actor.ID
	t.ReviewerUserID = &rev
	t.DecisionNote = note
	t.ApprovedAt = &now
	t.Version++
	m.tickets[id] = t
	return t, nil
}

func (m *memDataExportRepo) RejectWithAudit(_ context.Context, actor AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error) {
	t := m.tickets[id]
	t.Status = model.DataExportStatusRejected
	rev := actor.ID
	t.ReviewerUserID = &rev
	t.DecisionNote = note
	t.RejectedAt = &now
	m.tickets[id] = t
	return t, nil
}

func (m *memDataExportRepo) CancelWithAudit(_ context.Context, _ AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error) {
	t := m.tickets[id]
	t.Status = model.DataExportStatusCancelled
	t.DecisionNote = note
	t.CancelledAt = &now
	m.tickets[id] = t
	return t, nil
}

func (m *memDataExportRepo) RevokeWithAudit(_ context.Context, _ AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error) {
	t := m.tickets[id]
	t.Status = model.DataExportStatusRevoked
	t.DecisionNote = note
	t.RevokedAt = &now
	delete(m.artifacts, id)
	m.tickets[id] = t
	return t, nil
}

func (m *memDataExportRepo) ConsumeDownloadWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, now time.Time, decryptFn DataExportArtifactDecryptFunc) (model.DataExportTicket, []byte, error) {
	t, ok := m.tickets[id]
	if !ok {
		return model.DataExportTicket{}, nil, ErrDataExportNotFound
	}
	if t.RequesterUserID != actor.ID {
		return model.DataExportTicket{}, nil, ErrQueryCredentialForbidden
	}
	if t.Status != model.DataExportStatusReady || t.DownloadCount >= t.MaxDownloads {
		return model.DataExportTicket{}, nil, ErrDataExportConflict
	}
	if t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
		t.Status = model.DataExportStatusExpired
		delete(m.artifacts, id)
		m.tickets[id] = t
		return model.DataExportTicket{}, nil, ErrDataExportConflict
	}
	plain, err := decryptFn(ctx, id, m.artSHA[id], m.artifacts[id])
	if err != nil {
		return model.DataExportTicket{}, nil, err
	}
	t.DownloadCount++
	t.LastDownloadedAt = &now
	if t.DownloadCount >= t.MaxDownloads {
		t.Status = model.DataExportStatusConsumed
		delete(m.artifacts, id)
	}
	m.tickets[id] = t
	return t, plain, nil
}

func (m *memDataExportRepo) ClaimNextApproved(_ context.Context, workerID string, _ time.Duration, now time.Time) (model.DataExportTicket, bool, error) {
	for id, t := range m.tickets {
		if t.Status == model.DataExportStatusApproved {
			t.Status = model.DataExportStatusRunning
			t.StartedAt = &now
			m.lease[id] = workerID
			m.tickets[id] = t
			return t, true, nil
		}
	}
	return model.DataExportTicket{}, false, nil
}

func (m *memDataExportRepo) RenewLease(_ context.Context, id uint64, workerID string, _ time.Duration, _ time.Time) (bool, error) {
	return m.lease[id] == workerID, nil
}

func (m *memDataExportRepo) CompleteWithArtifact(_ context.Context, id uint64, workerID, _ string, ciphertext []byte, artifactSHA256 string, plaintextBytes int, rowCount uint64, truncated bool, projectedCols, maskedCols []string, now time.Time) (bool, error) {
	if m.lease[id] != workerID {
		return false, nil
	}
	t := m.tickets[id]
	t.Status = model.DataExportStatusReady
	t.CompletedAt = &now
	exp := now.Add(time.Duration(t.TTLHours) * time.Hour)
	t.ExpiresAt = &exp
	t.RowCount = rowCount
	t.Truncated = truncated
	t.ArtifactBytes = uint64(plaintextBytes)
	t.ArtifactSHA256 = artifactSHA256
	t.ProjectedColumns = projectedCols
	t.MaskedColumns = maskedCols
	m.artifacts[id] = ciphertext
	m.artSHA[id] = artifactSHA256
	delete(m.lease, id)
	m.tickets[id] = t
	return true, nil
}

func (m *memDataExportRepo) FailRunning(_ context.Context, id uint64, workerID, errorCode, errorMessage string, now time.Time) (bool, error) {
	if m.lease[id] != workerID {
		return false, nil
	}
	t := m.tickets[id]
	t.Status = model.DataExportStatusFailed
	t.CompletedAt = &now
	t.ErrorCode = errorCode
	t.ErrorMessage = errorMessage
	delete(m.lease, id)
	delete(m.artifacts, id)
	m.tickets[id] = t
	return true, nil
}

func (m *memDataExportRepo) SweepExpiredArtifacts(_ context.Context, now time.Time) ([]string, error) {
	var out []string
	for id, t := range m.tickets {
		if t.Status == model.DataExportStatusReady && t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
			t.Status = model.DataExportStatusExpired
			m.tickets[id] = t
			delete(m.artifacts, id)
			out = append(out, t.Engine)
		}
	}
	return out, nil
}

func (m *memDataExportRepo) SweepExpiredRunningLeases(_ context.Context, _ time.Time) ([]string, error) {
	return nil, nil
}

func TestExportArchiveBuilder_CSVFormulaNeutralizationAndNDJSON(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	revID := uint64(2)
	baseTicket := model.DataExportTicket{
		ID: 7, TargetResourceID: 22, Engine: "mysql", DatabaseName: "orders",
		StatementSHA256: strings.Repeat("a", 64), SpecSHA256: strings.Repeat("b", 64),
		Format: model.DataExportFormatCSV, MaxRows: 100, MaskingMode: model.DataExportMaskingModeRedactMasked,
		RequesterUserID: 1, ReviewerUserID: &revID,
	}

	b, err := newExportArchiveBuilder(baseTicket, []string{"id", "formula", "email"}, []string{"email"}, now, model.MaxDataExportArchiveBytes)
	if err != nil {
		t.Fatalf("newExportArchiveBuilder csv: %v", err)
	}
	s1, s2, s3 := "101", "=SUM(A1:A2)", maskedReplacement
	if err := b.WriteRow([]*string{&s1, &s2, &s3}); err != nil {
		t.Fatalf("WriteRow 1: %v", err)
	}
	s4 := "102"
	if err := b.WriteRow([]*string{&s4, nil, nil}); err != nil {
		t.Fatalf("WriteRow 2: %v", err)
	}
	zipBytes, zipSHA, err := b.Finish(2, false)
	if err != nil {
		t.Fatalf("Finish csv: %v", err)
	}
	sum := sha256.Sum256(zipBytes)
	if hex.EncodeToString(sum[:]) != zipSHA {
		t.Fatalf("sha mismatch")
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	if len(zr.File) != 2 || zr.File[0].Name != "export.csv" || zr.File[1].Name != "manifest.json" {
		t.Fatalf("unexpected zip entries: %+v", zr.File)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatalf("open export.csv: %v", err)
	}
	records, err := csv.NewReader(rc).ReadAll()
	_ = rc.Close()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("csv rows = %d, want 3", len(records))
	}
	if records[1][1] != "'=SUM(A1:A2)" || records[1][2] != "[MASKED]" {
		t.Fatalf("unexpected row 1: %+v", records[1])
	}
	if records[2][1] != "" || records[2][2] != "" {
		t.Fatalf("NULL cells should render empty in CSV, got: %+v", records[2])
	}

	// NDJSON with duplicate column names must disambiguate keys deterministically.
	jsonTicket := baseTicket
	jsonTicket.Format = model.DataExportFormatJSON
	jb, err := newExportArchiveBuilder(jsonTicket, []string{"id", "id", "email"}, []string{"email"}, now, model.MaxDataExportArchiveBytes)
	if err != nil {
		t.Fatalf("newExportArchiveBuilder json: %v", err)
	}
	if err := jb.WriteRow([]*string{&s1, &s4, &s3}); err != nil {
		t.Fatalf("WriteRow json: %v", err)
	}
	jZip, _, err := jb.Finish(1, true)
	if err != nil {
		t.Fatalf("Finish json: %v", err)
	}
	jzr, err := zip.NewReader(bytes.NewReader(jZip), int64(len(jZip)))
	if err != nil {
		t.Fatalf("zip json: %v", err)
	}
	jrc, _ := jzr.File[0].Open()
	jData, _ := io.ReadAll(jrc)
	_ = jrc.Close()
	if strings.TrimSpace(string(jData)) != `{"id":"101","id_2":"102","email":"[MASKED]"}` {
		t.Fatalf("unexpected ndjson line: %s", string(jData))
	}

	// Archive cap enforcement must abort with ErrDataExportTooLarge.
	tiny, err := newExportArchiveBuilder(jsonTicket, []string{"payload"}, nil, now, 128)
	if err != nil {
		t.Fatalf("tiny builder: %v", err)
	}
	big := strings.Repeat("abcdefghij0123456789", 40)
	var capErr error
	for i := 0; i < 20 && capErr == nil; i++ {
		capErr = tiny.WriteRow([]*string{&big})
	}
	if capErr == nil {
		_, _, capErr = tiny.Finish(20, false)
	}
	if !errors.Is(capErr, ErrDataExportTooLarge) {
		t.Fatalf("expected ErrDataExportTooLarge, got %v", capErr)
	}
}

func TestDataExportService_FullLifecycleGuardsAndWorker(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	clk := &stubDataExportClock{now: now}
	repo := newMemDataExportRepo()
	stepUp := &fakeDataExportStepUp{wantCode: "654321", enrolled: true}
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x5a}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	sampleZIP := []byte("PK\x03\x04sample-zip-payload")
	sampleSum := sha256.Sum256(sampleZIP)
	runner := &fakeDataExportRunner{
		preflightRes: DataExportPreflightResult{
			Target:             model.QueryTarget{ResourceID: 22, EnvironmentTier: model.EnvironmentTierProduction},
			Engine:             model.DataExportEngineMySQL,
			CanonicalStatement: "select id, email from customers",
			StatementSHA256:    sha256HexString("select id, email from customers"),
			ProjectedColumns:   []string{"id", "email"},
			MaskedColumns:      []string{"email"},
		},
		execRes: DataExportExecutionResult{
			ZipBytes:         sampleZIP,
			ArtifactSHA256:   hex.EncodeToString(sampleSum[:]),
			RowCount:         5,
			Truncated:        false,
			ProjectedColumns: []string{"id", "email"},
			MaskedColumns:    []string{"email"},
		},
	}

	svc := NewDataExportService(repo, runner, kr, stepUp, clk)
	worker := NewDataExportWorker(repo, runner, kr, clk, DataExportWorkerOptions{WorkerID: "test-worker"})

	editor := AuthenticatedUser{ID: 10, Role: "editor", Email: "editor@example.com"}
	admin := AuthenticatedUser{ID: 20, Role: "admin", Email: "admin@example.com"}
	viewer := AuthenticatedUser{ID: 30, Role: "viewer", Email: "viewer@example.com"}
	ctx := WithActorMFAState(context.Background(), true, true)

	// Viewer cannot submit.
	if _, err := svc.Submit(ctx, viewer, model.DataExportCreateRequest{
		TargetResourceID: 22, DatabaseName: "orders", Statement: "SELECT id, email FROM customers", Format: "csv", Reason: "quarterly audit",
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer submit = %v, want ErrQueryCredentialForbidden", err)
	}

	// Production row cap > 10,000 must fail validation.
	tooMany := 15000
	if _, err := svc.Submit(ctx, editor, model.DataExportCreateRequest{
		TargetResourceID: 22, DatabaseName: "orders", Statement: "SELECT id, email FROM customers", Format: "csv", MaxRows: &tooMany, Reason: "quarterly audit",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("prod maxRows > 10000 = %v, want ErrValidationFailed", err)
	}

	// Valid submission defaults production maxRows to 5000.
	ticket, err := svc.Submit(ctx, editor, model.DataExportCreateRequest{
		TargetResourceID: 22, DatabaseName: "orders", Statement: "SELECT id, email FROM customers", Format: "csv", Reason: "quarterly finance reconciliation",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if ticket.MaxRows != model.DefaultDataExportMaxRowsProd || ticket.Status != model.DataExportStatusPendingApproval {
		t.Fatalf("unexpected submitted ticket: %+v", ticket)
	}

	// Self-approval forbidden (and must NOT consume Step-Up TOTP).
	if _, err := svc.Approve(ctx, AuthenticatedUser{ID: 10, Role: "admin"}, ticket.ID, model.DataExportApproveRequest{
		ExpectedSpecSHA256: ticket.SpecSHA256, TOTPCode: "654321",
	}); !errors.Is(err, ErrDataExportSelfApprovalForbidden) {
		t.Fatalf("self-approval = %v, want ErrDataExportSelfApprovalForbidden", err)
	}
	if stepUp.calls != 0 {
		t.Fatalf("self-approval burned step-up TOTP (%d calls)", stepUp.calls)
	}

	// Wrong expectedSpecSha256 rejected BEFORE burning TOTP.
	if _, err := svc.Approve(ctx, admin, ticket.ID, model.DataExportApproveRequest{
		ExpectedSpecSHA256: strings.Repeat("f", 64), TOTPCode: "654321",
	}); !errors.Is(err, ErrDataExportConflict) {
		t.Fatalf("wrong specSha256 = %v, want ErrDataExportConflict", err)
	}
	if stepUp.calls != 0 {
		t.Fatalf("spec mismatch burned step-up TOTP (%d calls)", stepUp.calls)
	}

	// Missing Step-Up TOTP on production rejected.
	if _, err := svc.Approve(ctx, admin, ticket.ID, model.DataExportApproveRequest{
		ExpectedSpecSHA256: ticket.SpecSHA256,
	}); !errors.Is(err, ErrDataExportStepUpRequired) {
		t.Fatalf("missing TOTP = %v, want ErrDataExportStepUpRequired", err)
	}

	// Valid Step-Up TOTP approves ticket.
	approved, err := svc.Approve(ctx, admin, ticket.ID, model.DataExportApproveRequest{
		ExpectedSpecSHA256: ticket.SpecSHA256, TOTPCode: "654321", Note: "approved for finance",
	})
	if err != nil || approved.Status != model.DataExportStatusApproved {
		t.Fatalf("Approve: status=%q err=%v", approved.Status, err)
	}

	// Worker runs approved ticket and seals encrypted ZIP.
	claimed, err := worker.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("worker.RunOnce: claimed=%v err=%v", claimed, err)
	}
	ready, err := svc.GetByID(ctx, editor, ticket.ID)
	if err != nil || ready.Status != model.DataExportStatusReady || !ready.CanDownload {
		t.Fatalf("ready ticket unexpected: %+v err=%v", ready, err)
	}

	// Non-requester (even admin!) cannot download someone else's business data.
	if _, err := svc.Download(ctx, admin, ticket.ID); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("admin download requester's export = %v, want ErrQueryCredentialForbidden", err)
	}

	// Requester downloads ZIP -> status becomes consumed & artifact purged.
	dl, err := svc.Download(ctx, editor, ticket.ID)
	if err != nil {
		t.Fatalf("requester Download: %v", err)
	}
	if !bytes.Equal(dl.ZipBytes, sampleZIP) || dl.Ticket.Status != model.DataExportStatusConsumed {
		t.Fatalf("unexpected download payload: status=%q bytes=%d", dl.Ticket.Status, len(dl.ZipBytes))
	}
	if _, stillStored := repo.artifacts[ticket.ID]; stillStored {
		t.Fatalf("artifact ciphertext must be hard-deleted after final download")
	}

	// Second download rejected with conflict.
	if _, err := svc.Download(ctx, editor, ticket.ID); !errors.Is(err, ErrDataExportConflict) {
		t.Fatalf("second download = %v, want ErrDataExportConflict", err)
	}
}

func TestDataExportService_ManifestJSONValid(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	ticket := model.DataExportTicket{
		ID: 99, TargetResourceID: 5, Engine: "postgresql", DatabaseName: "appdb", SchemaName: "public",
		StatementSHA256: strings.Repeat("1", 64), SpecSHA256: strings.Repeat("2", 64),
		Format: model.DataExportFormatCSV, MaxRows: 50, MaskingMode: model.DataExportMaskingModeRedactMasked,
		RequesterUserID: 3,
	}
	b, err := newExportArchiveBuilder(ticket, []string{"id"}, nil, now, model.MaxDataExportArchiveBytes)
	if err != nil {
		t.Fatalf("builder: %v", err)
	}
	zipBytes, _, err := b.Finish(0, false)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("zip reader: %v", err)
	}
	rc, err := zr.File[1].Open()
	if err != nil {
		t.Fatalf("open manifest: %v", err)
	}
	defer func() { _ = rc.Close() }()
	var manifest model.DataExportManifest
	if err := json.NewDecoder(rc).Decode(&manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if manifest.SchemaVersion != model.DataExportManifestSchemaVersion || manifest.SchemaName != "public" {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
}

func TestExportCellFormatting_VerbatimAndFailClosed(t *testing.T) {
	// P1 #1 regression: values at 65,535 / 65,536 / 65,537 bytes, multibyte UTF-8,
	// and non-UTF-8 binary MUST be preserved 100% verbatim (never silently shortened).
	for _, size := range []int{65535, 65536, 65537, 131072} {
		val := strings.Repeat("a", size-1) + "Z"
		got, err := formatExportCellValue(val)
		if err != nil {
			t.Fatalf("size=%d: unexpected error: %v", size, err)
		}
		if len(got) != size || got[len(got)-1] != 'Z' {
			t.Fatalf("size=%d: value silently altered (len=%d tail=%q)", size, len(got), got[len(got)-1:])
		}
		gotBytes, err := formatExportBytes([]byte(val))
		if err != nil || gotBytes != val {
			t.Fatalf("formatExportBytes utf8 size=%d: err=%v len=%d", size, err, len(gotBytes))
		}
	}

	// Multibyte UTF-8 crossing 65,536-byte boundary stays intact.
	multi := strings.Repeat("中", 25000) // 75,000 bytes
	gotMulti, err := formatExportBytes([]byte(multi))
	if err != nil || gotMulti != multi {
		t.Fatalf("multibyte UTF-8 altered: err=%v len=%d want=%d", err, len(gotMulti), len(multi))
	}

	// Non-UTF-8 binary above 32,768 bytes stays intact as 0x<hex> without "..." truncation.
	rawBin := make([]byte, 40000)
	for i := range rawBin {
		rawBin[i] = 0xff
	}
	rawBin[len(rawBin)-1] = 0xab
	gotBin, err := formatExportBytes(rawBin)
	if err != nil {
		t.Fatalf("binary 40000B error: %v", err)
	}
	if !strings.HasPrefix(gotBin, "0x") || !strings.HasSuffix(gotBin, "ab") || strings.HasSuffix(gotBin, "...") {
		t.Fatalf("binary hex unexpected: prefix=%q suffix=%q len=%d", gotBin[:4], gotBin[len(gotBin)-4:], len(gotBin))
	}

	// Oversize cell above dataExportMaxCellBytes fails closed with ErrDataExportTooLarge.
	hugeUTF8 := strings.Repeat("x", dataExportMaxCellBytes+1)
	if _, err := formatExportCellValue(hugeUTF8); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("oversize UTF-8 = %v, want ErrDataExportTooLarge", err)
	}
	hugeBin := make([]byte, dataExportMaxCellBytes/2)
	hugeBin[0] = 0xff
	if _, err := formatExportBytes(hugeBin); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("oversize binary = %v, want ErrDataExportTooLarge", err)
	}

	// End-to-end archive round trip in both CSV and NDJSON for 65,537-byte value.
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	val65537 := strings.Repeat("a", 65536) + "Z"
	for _, format := range []string{model.DataExportFormatCSV, model.DataExportFormatJSON} {
		ticket := model.DataExportTicket{
			ID: 77, TargetResourceID: 5, Engine: "postgresql", DatabaseName: "appdb", SchemaName: "public",
			StatementSHA256: strings.Repeat("1", 64), SpecSHA256: strings.Repeat("2", 64),
			Format: format, MaxRows: 2, MaskingMode: model.DataExportMaskingModeRedactMasked, RequesterUserID: 3,
		}
		b, err := newExportArchiveBuilder(ticket, []string{"payload"}, nil, now, model.MaxDataExportArchiveBytes)
		if err != nil {
			t.Fatalf("builder %s: %v", format, err)
		}
		if err := b.WriteRow([]*string{&val65537}); err != nil {
			t.Fatalf("WriteRow %s: %v", format, err)
		}
		zipBytes, _, err := b.Finish(1, false)
		if err != nil {
			t.Fatalf("Finish %s: %v", format, err)
		}
		zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
		if err != nil {
			t.Fatalf("zip reader %s: %v", format, err)
		}
		rc, err := zr.File[0].Open()
		if err != nil {
			t.Fatalf("open %s: %v", format, err)
		}
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		if format == model.DataExportFormatCSV {
			recs, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
			if err != nil || len(recs) != 2 || recs[1][0] != val65537 {
				t.Fatalf("csv round trip failed: err=%v rows=%d len=%d", err, len(recs), len(recs[1][0]))
			}
		} else {
			var obj map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(raw), &obj); err != nil || obj["payload"] != val65537 {
				t.Fatalf("ndjson round trip failed: err=%v", err)
			}
		}
	}
}

func TestExportArchiveBuilder_SingleColumnEmptyAndCRLF(t *testing.T) {
	// P2 #2 regression: single-column NULL and empty-string rows must survive CSV round trips
	// with RFC 4180 CRLF endings while preserving embedded LF verbatim.
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	ticket := model.DataExportTicket{
		ID: 88, TargetResourceID: 5, Engine: "mysql", DatabaseName: "orders",
		StatementSHA256: strings.Repeat("1", 64), SpecSHA256: strings.Repeat("2", 64),
		Format: model.DataExportFormatCSV, MaxRows: 10, MaskingMode: model.DataExportMaskingModeRedactMasked,
		RequesterUserID: 3,
	}
	b, err := newExportArchiveBuilder(ticket, []string{"note"}, nil, now, model.MaxDataExportArchiveBytes)
	if err != nil {
		t.Fatalf("builder: %v", err)
	}
	vA, vEmpty, vB, vLF, vQuote := "A", "", "B", "line1\nline2", `say "hi", ok`
	rowsIn := [][]*string{
		{&vA},
		{nil},     // SQL NULL
		{&vEmpty}, // empty string
		{&vB},
		{&vLF},
		{&vQuote},
	}
	for _, r := range rowsIn {
		if err := b.WriteRow(r); err != nil {
			t.Fatalf("WriteRow: %v", err)
		}
	}
	zipBytes, _, err := b.Finish(uint64(len(rowsIn)), false)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("zip reader: %v", err)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatalf("open csv: %v", err)
	}
	rawBytes, _ := io.ReadAll(rc)
	_ = rc.Close()

	// Verify exact RFC 4180 CRLF record boundaries, quoted empty single-column lines,
	// and unmutated embedded LF inside quoted field.
	wantRaw := "note\r\nA\r\n\"\"\r\n\"\"\r\nB\r\n\"line1\nline2\"\r\n\"say \"\"hi\"\", ok\"\r\n"
	if string(rawBytes) != wantRaw {
		t.Fatalf("raw CSV mismatch:\ngot:  %q\nwant: %q", string(rawBytes), wantRaw)
	}

	parsed, err := csv.NewReader(bytes.NewReader(rawBytes)).ReadAll()
	if err != nil {
		t.Fatalf("csv.NewReader: %v", err)
	}
	if len(parsed) != 7 {
		t.Fatalf("parsed CSV row count = %d, want 7 (header + 6 rows); parsed=%+v", len(parsed), parsed)
	}
	if parsed[1][0] != "A" || parsed[2][0] != "" || parsed[3][0] != "" || parsed[4][0] != "B" || parsed[5][0] != vLF || parsed[6][0] != vQuote {
		t.Fatalf("parsed CSV values mismatch: %+v", parsed)
	}
}

type workerLifecycleFakeRepo struct {
	memDataExportRepo
	mu                sync.Mutex
	sweepCalls        atomic.Int64
	claimCalls        atomic.Int64
	continuousClaims  bool
	blockRenewOnCtx   bool
	renewEntered      chan struct{}
	renewCtxCancelled atomic.Bool
}

func (r *workerLifecycleFakeRepo) ClaimNextApproved(ctx context.Context, workerID string, leaseTTL time.Duration, now time.Time) (model.DataExportTicket, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.continuousClaims {
		id := uint64(r.claimCalls.Add(1))
		t := model.DataExportTicket{
			ID: id, TargetResourceID: 1, Engine: "mysql", DatabaseName: "orders",
			Format: model.DataExportFormatCSV, MaxRows: 10, TTLHours: 24, Status: model.DataExportStatusRunning,
		}
		r.tickets[id] = t
		r.lease[id] = workerID
		return t, true, nil
	}
	return r.memDataExportRepo.ClaimNextApproved(ctx, workerID, leaseTTL, now)
}

func (r *workerLifecycleFakeRepo) RenewLease(ctx context.Context, id uint64, workerID string, leaseTTL time.Duration, now time.Time) (bool, error) {
	if r.blockRenewOnCtx {
		select {
		case <-r.renewEntered:
		default:
			close(r.renewEntered)
		}
		<-ctx.Done()
		r.renewCtxCancelled.Store(true)
		return false, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.memDataExportRepo.RenewLease(ctx, id, workerID, leaseTTL, now)
}

func (r *workerLifecycleFakeRepo) CompleteWithArtifact(ctx context.Context, id uint64, workerID, keyID string, ciphertext []byte, artifactSHA256 string, plaintextBytes int, rowCount uint64, truncated bool, projectedCols, maskedCols []string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.memDataExportRepo.CompleteWithArtifact(ctx, id, workerID, keyID, ciphertext, artifactSHA256, plaintextBytes, rowCount, truncated, projectedCols, maskedCols, now)
}

func (r *workerLifecycleFakeRepo) FailRunning(ctx context.Context, id uint64, workerID, errorCode, errorMessage string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.memDataExportRepo.FailRunning(ctx, id, workerID, errorCode, errorMessage, now)
}

func (r *workerLifecycleFakeRepo) SweepExpiredArtifacts(ctx context.Context, now time.Time) ([]string, error) {
	r.sweepCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.memDataExportRepo.SweepExpiredArtifacts(ctx, now)
}

func (r *workerLifecycleFakeRepo) SweepExpiredRunningLeases(ctx context.Context, now time.Time) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.memDataExportRepo.SweepExpiredRunningLeases(ctx, now)
}

type slowRunner struct {
	delay time.Duration
	res   DataExportExecutionResult
	err   error
}

func (s *slowRunner) Preflight(_ context.Context, _ DataExportPreflightInput) (DataExportPreflightResult, error) {
	return DataExportPreflightResult{}, nil
}

func (s *slowRunner) Execute(ctx context.Context, _ model.DataExportTicket, _ time.Time) (DataExportExecutionResult, error) {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return DataExportExecutionResult{}, ctx.Err()
		}
	}
	if s.err != nil {
		return DataExportExecutionResult{}, s.err
	}
	return s.res, nil
}

func TestDataExportWorker_SweepNotStarvedAndRenewCancelsAndTooLargePersists(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x42}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("keyring: %v", err)
	}
	clock := &stubDataExportClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}

	// 1. P2 #4: Sweeper runs on schedule even while queue continuously claims approved work.
	t.Run("sweep runs under continuous queue load", func(t *testing.T) {
		repo := &workerLifecycleFakeRepo{
			memDataExportRepo: *newMemDataExportRepo(),
			continuousClaims:  true,
		}
		runner := &slowRunner{
			delay: 25 * time.Millisecond,
			res: DataExportExecutionResult{
				ZipBytes: []byte("PK"), ArtifactSHA256: strings.Repeat("a", 64),
				RowCount: 1, ProjectedColumns: []string{"id"},
			},
		}
		w := NewDataExportWorker(repo, runner, kr, clock, DataExportWorkerOptions{
			PollInterval:  10 * time.Millisecond,
			SweepInterval: 30 * time.Millisecond,
		})
		w.Start()

		deadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(deadline) {
			if repo.sweepCalls.Load() >= 2 && repo.claimCalls.Load() >= 2 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		_ = w.Close()
		if repo.sweepCalls.Load() < 2 {
			t.Fatalf("expected sweep loop to fire while queue stayed busy, got sweepCalls=%d claimCalls=%d",
				repo.sweepCalls.Load(), repo.claimCalls.Load())
		}
	})

	// 2. P2 #5: In-flight RenewLease receives context cancellation on completion so Close never hangs.
	t.Run("in-flight RenewLease cancelled on worker Close", func(t *testing.T) {
		repo := &workerLifecycleFakeRepo{
			memDataExportRepo: *newMemDataExportRepo(),
			blockRenewOnCtx:   true,
			renewEntered:      make(chan struct{}),
		}
		now := clock.Now()
		repo.tickets[1] = model.DataExportTicket{
			ID: 1, TargetResourceID: 1, Engine: "mysql", DatabaseName: "orders",
			Format: model.DataExportFormatCSV, MaxRows: 10, TTLHours: 24,
			Status: model.DataExportStatusApproved, ApprovedAt: &now,
		}
		runner := &slowRunner{delay: 10 * time.Second}
		w := NewDataExportWorker(repo, runner, kr, clock, DataExportWorkerOptions{})
		w.renewInterval = 15 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := w.RunOnce(ctx)
			done <- err
		}()
		select {
		case <-repo.renewEntered:
		case <-time.After(1 * time.Second):
			t.Fatal("RenewLease was never entered")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(1 * time.Second):
			t.Fatal("RunOnce did not exit promptly after context cancellation while RenewLease was blocked")
		}
		if !repo.renewCtxCancelled.Load() {
			t.Fatal("expected blocked RenewLease context to be cancelled on shutdown")
		}
	})

	// 3. P2 #7: Worker archive overflow persists status=failed, errorCode=data_export_too_large, zero artifact.
	t.Run("archive overflow fails ticket with data_export_too_large and no artifact", func(t *testing.T) {
		repo := &workerLifecycleFakeRepo{
			memDataExportRepo: *newMemDataExportRepo(),
		}
		now := clock.Now()
		repo.tickets[1] = model.DataExportTicket{
			ID: 1, TargetResourceID: 1, Engine: "mysql", DatabaseName: "orders",
			Format: model.DataExportFormatCSV, MaxRows: 10, TTLHours: 24,
			Status: model.DataExportStatusApproved, ApprovedAt: &now,
		}
		runner := &slowRunner{err: ErrDataExportTooLarge}
		w := NewDataExportWorker(repo, runner, kr, clock, DataExportWorkerOptions{})
		claimed, err := w.RunOnce(context.Background())
		if err != nil || !claimed {
			t.Fatalf("RunOnce: claimed=%v err=%v", claimed, err)
		}
		got := repo.tickets[1]
		if got.Status != model.DataExportStatusFailed || got.ErrorCode != "data_export_too_large" {
			t.Fatalf("unexpected failed ticket: status=%q errorCode=%q", got.Status, got.ErrorCode)
		}
		if _, hasArt := repo.artifacts[1]; hasArt {
			t.Fatal("oversize failed ticket must not persist any artifact")
		}
	})
}

func TestDataExportService_StepUpVerifiedPropagationAndConcurrentPromotionTOCTOU(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	clk := &stubDataExportClock{now: now}
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x5b}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	admin := AuthenticatedUser{ID: 20, Role: "admin", Email: "admin@example.com"}
	ctx := WithActorMFAState(context.Background(), true, true)
	spec := strings.Repeat("a", 64)

	t.Run("staging approval passes stepUpVerified=false and succeeds when still staging", func(t *testing.T) {
		repo := newMemDataExportRepo()
		repo.tickets[1] = model.DataExportTicket{
			ID: 1, TargetResourceID: 22, TargetEnvironment: "staging", TargetTier: model.EnvironmentTierStaging,
			Engine: model.DataExportEngineMySQL, DatabaseName: "orders",
			SpecSHA256: spec, Status: model.DataExportStatusPendingApproval,
			RequesterUserID: 10, Version: 1, CreatedAt: now, UpdatedAt: now,
		}
		stepUp := &fakeDataExportStepUp{wantCode: "654321", enrolled: true}
		svc := NewDataExportService(repo, &fakeDataExportRunner{}, kr, stepUp, clk)

		approved, err := svc.Approve(ctx, admin, 1, model.DataExportApproveRequest{
			ExpectedSpecSHA256: spec,
			Note:               "staging ok",
		})
		if err != nil {
			t.Fatalf("Approve staging: %v", err)
		}
		if approved.Status != model.DataExportStatusApproved {
			t.Fatalf("status = %q, want approved", approved.Status)
		}
		if repo.lastApproveStepUp {
			t.Fatal("staging approval without TOTP must pass stepUpVerified=false")
		}
		if stepUp.calls != 0 {
			t.Fatalf("staging approval should not invoke stepUp verifier, got %d calls", stepUp.calls)
		}
	})

	t.Run("production approval verifies TOTP and passes stepUpVerified=true", func(t *testing.T) {
		repo := newMemDataExportRepo()
		repo.tickets[2] = model.DataExportTicket{
			ID: 2, TargetResourceID: 22, TargetEnvironment: "production", TargetTier: model.EnvironmentTierProduction,
			Engine: model.DataExportEngineMySQL, DatabaseName: "orders",
			SpecSHA256: spec, Status: model.DataExportStatusPendingApproval,
			RequesterUserID: 10, Version: 1, CreatedAt: now, UpdatedAt: now,
		}
		stepUp := &fakeDataExportStepUp{wantCode: "654321", enrolled: true}
		svc := NewDataExportService(repo, &fakeDataExportRunner{}, kr, stepUp, clk)

		approved, err := svc.Approve(ctx, admin, 2, model.DataExportApproveRequest{
			ExpectedSpecSHA256: spec,
			TOTPCode:           "654321",
		})
		if err != nil {
			t.Fatalf("Approve prod: %v", err)
		}
		if approved.Status != model.DataExportStatusApproved {
			t.Fatalf("status = %q, want approved", approved.Status)
		}
		if !repo.lastApproveStepUp {
			t.Fatal("production approval with valid TOTP must pass stepUpVerified=true")
		}
		if stepUp.calls != 1 {
			t.Fatalf("stepUp.calls = %d, want 1", stepUp.calls)
		}
	})

	t.Run("concurrent staging-to-production promotion after GetByID preflight fails closed", func(t *testing.T) {
		repo := newMemDataExportRepo()
		repo.tickets[3] = model.DataExportTicket{
			ID: 3, TargetResourceID: 22, TargetEnvironment: "staging", TargetTier: model.EnvironmentTierStaging,
			Engine: model.DataExportEngineMySQL, DatabaseName: "orders",
			SpecSHA256: spec, Status: model.DataExportStatusPendingApproval,
			RequesterUserID: 10, Version: 1, CreatedAt: now, UpdatedAt: now,
		}
		repo.promoteOnGetByID = map[uint64]string{3: model.EnvironmentTierProduction}
		stepUp := &fakeDataExportStepUp{wantCode: "654321", enrolled: true}
		svc := NewDataExportService(repo, &fakeDataExportRunner{}, kr, stepUp, clk)

		// Preflight GetByID sees staging (so no TOTP is verified), then target flips to
		// production before ApproveWithAudit executes inside the transaction.
		_, err := svc.Approve(ctx, admin, 3, model.DataExportApproveRequest{
			ExpectedSpecSHA256: spec,
		})
		if !errors.Is(err, ErrDataExportStepUpRequired) {
			t.Fatalf("concurrent promotion Approve err = %v, want ErrDataExportStepUpRequired", err)
		}
		if repo.lastApproveStepUp {
			t.Fatal("expected stepUpVerified=false on staging preflight path")
		}
		if repo.tickets[3].Status != model.DataExportStatusPendingApproval {
			t.Fatalf("ticket status mutated to %q despite TOCTOU rejection", repo.tickets[3].Status)
		}
	})
}
