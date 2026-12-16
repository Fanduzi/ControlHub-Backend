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
	nextID    uint64
	tickets   map[uint64]model.DataExportTicket
	artifacts map[uint64][]byte
	artSHA    map[uint64]string
	lease     map[uint64]string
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
	return t, nil
}

func (m *memDataExportRepo) ApproveWithAudit(_ context.Context, actor AuthenticatedUser, id uint64, expectedSpec, note string, now time.Time) (model.DataExportTicket, error) {
	t, ok := m.tickets[id]
	if !ok {
		return model.DataExportTicket{}, ErrDataExportNotFound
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
