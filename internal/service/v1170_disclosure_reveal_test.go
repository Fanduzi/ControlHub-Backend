package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

type fakeRevealAccessStore struct {
	*fakeQueryAccessStore
	tiers            map[uint64]*string
	pgDefaultSchemas map[string]string
}

func newFakeRevealAccessStore() *fakeRevealAccessStore {
	base := newFakeQueryAccessStore()
	base.targets[24] = struct{ displayName, engine string }{displayName: "Billing PG Prod", engine: "postgresql"}
	dev := model.EnvironmentTierDevelopment
	prod := model.EnvironmentTierProduction
	return &fakeRevealAccessStore{
		fakeQueryAccessStore: base,
		tiers: map[uint64]*string{
			22: &dev,
			23: &prod,
			24: &prod,
		},
		pgDefaultSchemas: map[string]string{
			"24/billing": "finance",
		},
	}
}

func (s *fakeRevealAccessStore) GetQueryTargetTier(_ context.Context, targetResourceID uint64) (bool, *string, error) {
	if _, ok := s.targets[targetResourceID]; !ok {
		return false, nil, nil
	}
	return true, s.tiers[targetResourceID], nil
}

func (s *fakeRevealAccessStore) GetQueryTargetInfo(_ context.Context, targetResourceID uint64) (bool, string, *string, error) {
	t, ok := s.targets[targetResourceID]
	if !ok {
		return false, "", nil, nil
	}
	return true, t.engine, s.tiers[targetResourceID], nil
}

func (s *fakeRevealAccessStore) GetPGDefaultSchema(_ context.Context, targetResourceID uint64, databaseName string) (string, error) {
	if targetResourceID == 24 && databaseName == "billing" {
		return s.pgDefaultSchemas["24/billing"], nil
	}
	return "", nil
}

func (s *fakeRevealAccessStore) Create(_ context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error) {
	id := s.nextID
	s.nextID++
	t := s.targets[input.TargetResourceID]
	req := model.QueryAccessRequest{
		ID:                       id,
		Kind:                     input.Kind,
		TargetResourceID:         input.TargetResourceID,
		TargetDisplayName:        t.displayName,
		TargetEngine:             t.engine,
		DatabaseName:             input.DatabaseName,
		SchemaName:               input.SchemaName,
		ObjectName:               input.ObjectName,
		ColumnName:               input.ColumnName,
		RequesterUserID:          requesterUserID,
		RequesterEmail:           s.users[requesterUserID],
		Reason:                   input.Reason,
		RequestedDurationMinutes: input.RequestedDurationMinutes,
		Status:                   model.QueryAccessRequestStatusPending,
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	s.requests[id] = req
	return req, nil
}

type fakeRevealPolicyReader struct {
	policies map[DisclosurePolicyScope]model.ResultDisclosurePolicy
}

func (r *fakeRevealPolicyReader) ListByTarget(_ context.Context, _ uint64) ([]model.ResultDisclosurePolicy, error) {
	return nil, nil
}

func (r *fakeRevealPolicyReader) GetByScope(_ context.Context, _ uint64, database, schema, object, column string) (model.ResultDisclosurePolicy, error) {
	p, ok := r.policies[DisclosurePolicyScope{Database: database, Schema: schema, Object: object, Column: column}]
	if !ok {
		return model.ResultDisclosurePolicy{}, sql.ErrNoRows
	}
	return p, nil
}

type fakeActiveRevealGrantReader struct {
	grants []model.QueryDisclosureRevealGrant
	err    error
	calls  int
}

func (r *fakeActiveRevealGrantReader) ListActiveRevealGrants(_ context.Context, callerUserID, targetResourceID uint64, databaseName string, now time.Time) ([]model.QueryDisclosureRevealGrant, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	var out []model.QueryDisclosureRevealGrant
	for _, g := range r.grants {
		if g.RequesterUserID == callerUserID && g.TargetResourceID == targetResourceID && g.DatabaseName == databaseName && g.ExpiresAt.After(now) {
			out = append(out, g)
		}
	}
	return out, nil
}

func TestV1170QueryAccessRequestService_DisclosureRevealLifecycle(t *testing.T) {
	clock := &fakeQueryAccessClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	store := newFakeRevealAccessStore()
	audit := &fakeQueryAccessAuditWriter{}
	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "orders", Schema: "", Object: "customers", Column: "email"}:       {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "orders", Schema: "", Object: "customers", Column: "id"}:          {Mode: model.ResultDisclosureRawCopyAllowed},
			{Database: "billing", Schema: "finance", Object: "invoices", Column: "iban"}: {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	svc := NewQueryAccessRequestService(store, audit, clock).WithDisclosurePolicyReader(policies)

	editor := AuthenticatedUser{ID: 7, Role: "editor", Email: "editor@example.com"}
	viewer := AuthenticatedUser{ID: 11, Role: "viewer", Email: "viewer@example.com"}
	admin1 := AuthenticatedUser{ID: 1, Role: "admin", Email: "admin1@example.com"}

	// 1. target_access / export_exception reject column-scope fields and short durations.
	if _, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Should fail",
		RequestedDurationMinutes: 60,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("target_access with object/column err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindExportException,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		Reason:                   "Short duration rejected on export_exception",
		RequestedDurationMinutes: 15,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("export_exception with 15m err = %v, want ErrValidationFailed", err)
	}

	// 2. Personal machine token strictly denied on disclosure_reveal.
	personalCtx := WithPersonalMachineCaller(context.Background(), 7, 99)
	if _, err := svc.Submit(personalCtx, editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Machine token must fail",
		RequestedDurationMinutes: 15,
	}); !errors.Is(err, ErrMachineScopeDenied) {
		t.Fatalf("personal token disclosure_reveal err = %v, want ErrMachineScopeDenied", err)
	}

	// 3. Duration bounds (1440 rejected), missing fields, non-empty schema on MySQL, unconfigured/blocked, raw_copy_allowed rejected.
	for _, tc := range []struct {
		name string
		in   model.QueryAccessRequestCreateInput
	}{
		{
			name: "1440m rejected",
			in: model.QueryAccessRequestCreateInput{
				Kind: model.QueryAccessRequestKindDisclosureReveal, TargetResourceID: 23,
				DatabaseName: "orders", ObjectName: "customers", ColumnName: "email",
				Reason: "Too long", RequestedDurationMinutes: 1440,
			},
		},
		{
			name: "missing objectName",
			in: model.QueryAccessRequestCreateInput{
				Kind: model.QueryAccessRequestKindDisclosureReveal, TargetResourceID: 23,
				DatabaseName: "orders", ColumnName: "email",
				Reason: "Missing table", RequestedDurationMinutes: 15,
			},
		},
		{
			name: "non-empty schema on MySQL",
			in: model.QueryAccessRequestCreateInput{
				Kind: model.QueryAccessRequestKindDisclosureReveal, TargetResourceID: 23,
				DatabaseName: "orders", SchemaName: "public", ObjectName: "customers", ColumnName: "email",
				Reason: "Wrong engine schema", RequestedDurationMinutes: 15,
			},
		},
		{
			name: "unconfigured blocked column",
			in: model.QueryAccessRequestCreateInput{
				Kind: model.QueryAccessRequestKindDisclosureReveal, TargetResourceID: 23,
				DatabaseName: "orders", ObjectName: "customers", ColumnName: "secret_note",
				Reason: "Must stay blocked", RequestedDurationMinutes: 15,
			},
		},
		{
			name: "already raw_copy_allowed column",
			in: model.QueryAccessRequestCreateInput{
				Kind: model.QueryAccessRequestKindDisclosureReveal, TargetResourceID: 23,
				DatabaseName: "orders", ObjectName: "customers", ColumnName: "id",
				Reason: "Already raw", RequestedDurationMinutes: 15,
			},
		},
	} {
		if _, err := svc.Submit(context.Background(), editor, tc.in); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("%s: err = %v, want ErrValidationFailed", tc.name, err)
		}
	}

	// 4. Valid MySQL disclosure_reveal submit + duplicate pending conflict + other user allowed.
	created, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Verify customer delivery bounce",
		RequestedDurationMinutes: 30,
	})
	if err != nil {
		t.Fatalf("Submit valid disclosure_reveal: %v", err)
	}
	if created.Kind != model.QueryAccessRequestKindDisclosureReveal || created.ObjectName != "customers" || created.ColumnName != "email" || created.SchemaName != "" {
		t.Fatalf("unexpected created reveal request: %+v", created)
	}

	// Same requester + exact same column while pending -> conflict.
	if _, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Duplicate",
		RequestedDurationMinutes: 15,
	}); !errors.Is(err, ErrQueryAccessRequestConflict) {
		t.Fatalf("duplicate pending reveal err = %v, want ErrQueryAccessRequestConflict", err)
	}

	// Different requester for same column is allowed.
	if _, err := svc.Submit(context.Background(), viewer, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Viewer ticket check",
		RequestedDurationMinutes: 15,
	}); err != nil {
		t.Fatalf("second requester submit failed: %v", err)
	}

	// 5. PG target omitted schemaName normalizes to connection default_schema ("finance").
	pgCreated, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         24,
		DatabaseName:             "billing",
		ObjectName:               "invoices",
		ColumnName:               "iban",
		Reason:                   "Check settlement IBAN",
		RequestedDurationMinutes: 60,
	})
	if err != nil {
		t.Fatalf("PG disclosure_reveal with default schema: %v", err)
	}
	if pgCreated.SchemaName != "finance" {
		t.Fatalf("PG normalized schemaName = %q, want finance", pgCreated.SchemaName)
	}

	// 6. Approve enforces production MFA, <= requestedDurationMinutes, and <= 240.
	unenrolledProdCtx := WithActorMFAState(context.Background(), false, true)
	if _, err := svc.Approve(unenrolledProdCtx, admin1, created.ID, model.QueryAccessRequestApproveInput{}); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("unenrolled prod approve err = %v, want ErrMFAEnrollmentRequired", err)
	}
	enrolledProdCtx := WithActorMFAState(context.Background(), true, true)
	tooLong := 60 // requested was 30
	if _, err := svc.Approve(enrolledProdCtx, admin1, created.ID, model.QueryAccessRequestApproveInput{
		ApprovedDurationMinutes: &tooLong,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("approve > requested err = %v, want ErrValidationFailed", err)
	}
	maxDur := 1440
	if _, err := svc.Approve(enrolledProdCtx, admin1, created.ID, model.QueryAccessRequestApproveInput{
		ApprovedDurationMinutes: &maxDur,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("approve 1440m err = %v, want ErrValidationFailed", err)
	}

	fifteen := 15
	approved, err := svc.Approve(enrolledProdCtx, admin1, created.ID, model.QueryAccessRequestApproveInput{
		ApprovedDurationMinutes: &fifteen,
		DecisionNote:            "Approved 15m",
	})
	if err != nil {
		t.Fatalf("Approve valid reveal: %v", err)
	}
	if approved.EffectiveStatus != model.QueryAccessRequestEffectiveStatusActive ||
		approved.ApprovedDurationMinutes == nil || *approved.ApprovedDurationMinutes != 15 ||
		approved.ExpiresAt == nil || !approved.ExpiresAt.Equal(clock.now.Add(15*time.Minute)) {
		t.Fatalf("unexpected approved reveal: %+v", approved)
	}
}

func TestV1170MySQLDisclosureRevealRuntimeAndProvenance(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := &fakeQueryAccessClock{now: now}
	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "orders", Schema: "", Object: "customers", Column: "id"}:    {Mode: model.ResultDisclosureRawCopyAllowed},
			{Database: "orders", Schema: "", Object: "customers", Column: "email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "orders", Schema: "", Object: "customers", Column: "Phone"}: {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	inspector := &fakeSchemaInspector{
		detail: &ObjectDetail{
			Columns: []ColumnSummary{
				{Name: "id"},
				{Name: "email"},
				{Name: "Phone"},
				{Name: "secret"},
			},
		},
	}
	grants := &fakeActiveRevealGrantReader{
		grants: []model.QueryDisclosureRevealGrant{
			{
				RequestID:        42,
				RequesterUserID:  7,
				TargetResourceID: 10,
				DatabaseName:     "orders",
				SchemaName:       "",
				ObjectName:       "customers",
				ColumnName:       "email",
				ExpiresAt:        now.Add(15 * time.Minute),
			},
			// Wrong-case grant ("phone" vs canonical "Phone") must NOT match under exact binary key matching!
			{
				RequestID:        43,
				RequesterUserID:  7,
				TargetResourceID: 10,
				DatabaseName:     "orders",
				SchemaName:       "",
				ObjectName:       "customers",
				ColumnName:       "phone",
				ExpiresAt:        now.Add(15 * time.Minute),
			},
			// Even if a bogus grant existed for unconfigured column "secret", disclosure MUST stay blocked.
			{
				RequestID:        99,
				RequesterUserID:  7,
				TargetResourceID: 10,
				DatabaseName:     "orders",
				SchemaName:       "",
				ObjectName:       "customers",
				ColumnName:       "secret",
				ExpiresAt:        now.Add(15 * time.Minute),
			},
		},
	}

	svc := NewQueryDisclosureService(policies, nil, inspector, &fakeTargetRepo{}).WithRevealGrants(grants, clock)
	const dsn = "ro:pass@tcp(127.0.0.1:3306)/orders"

	// 1. Caller 7 gets plaintext on `email`, wrong-case grant ("phone") does NOT reveal `Phone`, provenance populated.
	ctx7 := withDisclosureRevealCaller(context.Background(), 7)
	plan, err := svc.Preflight(ctx7, dsn, 10, GuardedQuery{OriginalStatement: "SELECT id, email, Phone FROM customers"})
	if err != nil {
		t.Fatalf("Preflight caller 7: %v", err)
	}
	if gotIDs := collectPlanRevealGrantIDs(plan); !slices.Equal(gotIDs, []uint64{42}) {
		t.Fatalf("reveal grant IDs = %v, want [42]", gotIDs)
	}
	cols, rows, err := svc.Apply(plan, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "email", DatabaseType: "VARCHAR"},
		{Name: "Phone", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "alice@example.com", "555-0199"}})
	if err != nil {
		t.Fatalf("Apply caller 7: %v", err)
	}
	if cols[0].SourceTable != "customers" || cols[0].SourceColumn != "id" || cols[0].RevealGrantID != 0 {
		t.Fatalf("col[0] provenance = %+v", cols[0])
	}
	if cols[1].DisplayMode != model.ResultDisclosureRawCopyAllowed || !cols[1].CopyAllowed || cols[1].SourceTable != "customers" || cols[1].SourceColumn != "email" || cols[1].RevealGrantID != 42 || cols[1].RevealGrantExpiresAt == nil {
		t.Fatalf("col[1] revealed = %+v", cols[1])
	}
	if rows[0][1] != "alice@example.com" {
		t.Fatalf("row[0][1] = %v, want plaintext alice@example.com", rows[0][1])
	}
	// Case-sensitive binary key check: grant for "phone" must NOT reveal "Phone".
	if cols[2].DisplayMode != model.ResultDisclosureMaskedNoCopy || cols[2].CopyAllowed || cols[2].RevealGrantID != 0 || rows[0][2] != "[MASKED]" {
		t.Fatalf("col[2] case-sensitive check failed: col=%+v val=%v", cols[2], rows[0][2])
	}

	// 2. Different user (caller 8) stays masked!
	ctx8 := withDisclosureRevealCaller(context.Background(), 8)
	plan8, err := svc.Preflight(ctx8, dsn, 10, GuardedQuery{OriginalStatement: "SELECT id, email FROM customers"})
	if err != nil {
		t.Fatalf("Preflight caller 8: %v", err)
	}
	if plan8.Columns[1].Mode != model.ResultDisclosureMaskedNoCopy || plan8.Columns[1].RevealGrantID != 0 {
		t.Fatalf("caller 8 must not inherit caller 7 grant: %+v", plan8.Columns[1])
	}

	// 3. Personal machine context NEVER applies reveal grants even if reveal caller key were set!
	personalCtx := WithPersonalMachineCaller(ctx7, 7, 5)
	planPersonal, err := svc.Preflight(personalCtx, dsn, 10, GuardedQuery{OriginalStatement: "SELECT id, email FROM customers"})
	if err != nil {
		t.Fatalf("Preflight personal ctx: %v", err)
	}
	if planPersonal.Columns[1].Mode != model.ResultDisclosureMaskedNoCopy || planPersonal.Columns[1].RevealGrantID != 0 {
		t.Fatalf("personal machine context must never reveal: %+v", planPersonal.Columns[1])
	}

	// 4. Data export / bare context without reveal caller NEVER applies reveal grants!
	planExport, err := svc.Preflight(context.Background(), dsn, 10, GuardedQuery{OriginalStatement: "SELECT id, email FROM customers"})
	if err != nil {
		t.Fatalf("Preflight bare ctx: %v", err)
	}
	if planExport.Columns[1].Mode != model.ResultDisclosureMaskedNoCopy || planExport.Columns[1].RevealGrantID != 0 {
		t.Fatalf("bare context (data export) must never reveal: %+v", planExport.Columns[1])
	}

	// 5. Unconfigured/blocked column ALWAYS fails closed even if a grant exists!
	if _, err := svc.Preflight(ctx7, dsn, 10, GuardedQuery{OriginalStatement: "SELECT secret FROM customers"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
		t.Fatalf("unconfigured column err = %v, want ErrQueryDisclosureBlocked", err)
	}

	// 6. Exact expiry boundary (now == expires_at): immediately re-masks!
	clock.now = now.Add(15 * time.Minute)
	planExpired, err := svc.Preflight(ctx7, dsn, 10, GuardedQuery{OriginalStatement: "SELECT id, email FROM customers"})
	if err != nil {
		t.Fatalf("Preflight expired: %v", err)
	}
	if planExpired.Columns[1].Mode != model.ResultDisclosureMaskedNoCopy || planExpired.Columns[1].RevealGrantID != 0 {
		t.Fatalf("expired grant must immediately re-mask: %+v", planExpired.Columns[1])
	}
}

func TestV1170PGDisclosureRevealMultiSourceAndProvenance(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := &fakeQueryAccessClock{now: now}
	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "discdb", Schema: "sales", Object: "customers", Column: "id"}:    {Mode: model.ResultDisclosureRawCopyAllowed},
			{Database: "discdb", Schema: "sales", Object: "customers", Column: "email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "discdb", Schema: "sales", Object: "customers", Column: "ssn"}:   {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}

	rw := &pgsql.RewriteResult{
		SourceCatalog: map[pgsql.SourceOccurrenceID]pgsql.SourceOccurrence{
			1: {ID: 1, Kind: pgsql.SourceEntityRangeVar, RefID: 10, HasRefID: true},
		},
		PublicProofs: []pgsql.PublicColumnProof{
			// Col 0: single-source masked email
			{
				Resolution: pgsql.ProofComplete,
				Dependencies: []pgsql.SourceRef{
					{Occurrence: 1, Slot: pgsql.SourceSlot{Kind: pgsql.SourceSlotColumn, Ordinal: 1}},
				},
			},
			// Col 1: multi-source expression depending on BOTH masked email and masked ssn
			{
				Resolution: pgsql.ProofComplete,
				Dependencies: []pgsql.SourceRef{
					{Occurrence: 1, Slot: pgsql.SourceSlot{Kind: pgsql.SourceSlotColumn, Ordinal: 1}},
					{Occurrence: 1, Slot: pgsql.SourceSlot{Kind: pgsql.SourceSlotColumn, Ordinal: 2}},
				},
			},
		},
	}
	bind := &PGBindResult{
		Refs: map[pgsql.RefID]*PGBoundRef{
			10: {
				TouchConfirmed: true,
				Schema:         "sales",
				CatalogName:    "customers",
				Columns: []pgsql.ColumnMetadata{
					{Name: "id"},
					{Name: "email"},
					{Name: "ssn"},
				},
			},
		},
	}

	// Grant ONLY on email: col 0 elevates (and carries single-column provenance), col 1 stays masked (missing ssn grant, empty single-column provenance)!
	onlyEmailGrants := &fakeActiveRevealGrantReader{
		grants: []model.QueryDisclosureRevealGrant{
			{RequestID: 101, RequesterUserID: 7, TargetResourceID: 55, DatabaseName: "discdb", SchemaName: "sales", ObjectName: "customers", ColumnName: "email", ExpiresAt: now.Add(30 * time.Minute)},
		},
	}
	plan1, err := resolvePGDisclosurePlanWithGrants(context.Background(), policies, onlyEmailGrants, 7, clock, 55, "discdb", rw, bind)
	if err != nil {
		t.Fatalf("resolvePGDisclosurePlanWithGrants (partial): %v", err)
	}
	if plan1.columns[0].mode != model.ResultDisclosureRawCopyAllowed || plan1.columns[0].revealGrantID != 101 ||
		plan1.columns[0].sourceSchema != "sales" || plan1.columns[0].sourceTable != "customers" || plan1.columns[0].sourceColumn != "email" {
		t.Fatalf("col[0] unexpected: %+v", plan1.columns[0])
	}
	if plan1.columns[1].mode != model.ResultDisclosureMaskedNoCopy || plan1.columns[1].revealGrantID != 0 ||
		plan1.columns[1].sourceTable != "" || plan1.columns[1].sourceColumn != "" {
		t.Fatalf("col[1] must stay masked with empty single-col provenance: %+v", plan1.columns[1])
	}

	// Grants on BOTH email (30m) and ssn (15m): col 1 elevates, picks earliest expiry (grant 102 @ 15m), records BOTH [101, 102] for audit!
	bothGrants := &fakeActiveRevealGrantReader{
		grants: []model.QueryDisclosureRevealGrant{
			{RequestID: 101, RequesterUserID: 7, TargetResourceID: 55, DatabaseName: "discdb", SchemaName: "sales", ObjectName: "customers", ColumnName: "email", ExpiresAt: now.Add(30 * time.Minute)},
			{RequestID: 102, RequesterUserID: 7, TargetResourceID: 55, DatabaseName: "discdb", SchemaName: "sales", ObjectName: "customers", ColumnName: "ssn", ExpiresAt: now.Add(15 * time.Minute)},
		},
	}
	plan2, err := resolvePGDisclosurePlanWithGrants(context.Background(), policies, bothGrants, 7, clock, 55, "discdb", rw, bind)
	if err != nil {
		t.Fatalf("resolvePGDisclosurePlanWithGrants (both): %v", err)
	}
	if plan2.columns[1].mode != model.ResultDisclosureRawCopyAllowed || plan2.columns[1].revealGrantID != 102 ||
		!slices.Equal(plan2.columns[1].revealGrantIDs, []uint64{101, 102}) {
		t.Fatalf("col[1] both grants unexpected: %+v", plan2.columns[1])
	}
}

type mutableCountingInspector struct {
	detail *ObjectDetail
	calls  int
}

func (i *mutableCountingInspector) ListDatabases(context.Context, string, string, bool, int, int) ([]DatabaseSummary, model.PageInfo, error) {
	return nil, model.PageInfo{}, nil
}

func (i *mutableCountingInspector) ListObjects(context.Context, string, string, string, string, int, int) ([]ObjectSummary, model.PageInfo, error) {
	return nil, model.PageInfo{}, nil
}

func (i *mutableCountingInspector) GetObjectDetails(context.Context, string, string, string, string) (*ObjectDetail, error) {
	i.calls++
	return i.detail, nil
}

func (i *mutableCountingInspector) GetTableDefinition(context.Context, string, string, string) (*TableDefinition, error) {
	return nil, nil
}

func (i *mutableCountingInspector) GetRelationshipMap(context.Context, string, string, string) (*RelationshipMapResult, error) {
	return nil, nil
}

func TestV1170WildcardSchemaDriftFailsClosedAndInvalidatesCache(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := &fakeQueryAccessClock{now: now}
	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "sandbox", Schema: "", Object: "customers", Column: "id"}:    {Mode: model.ResultDisclosureRawCopyAllowed},
			{Database: "sandbox", Schema: "", Object: "customers", Column: "email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "sandbox", Schema: "", Object: "customers", Column: "ssn"}:   {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	grants := &fakeActiveRevealGrantReader{
		grants: []model.QueryDisclosureRevealGrant{
			{
				RequestID:        77,
				RequesterUserID:  7,
				TargetResourceID: 9001,
				DatabaseName:     "sandbox",
				ObjectName:       "customers",
				ColumnName:       "email",
				ExpiresAt:        now.Add(15 * time.Minute),
			},
		},
	}
	inspector := &mutableCountingInspector{
		detail: &ObjectDetail{
			Columns: []ColumnSummary{{Name: "id"}, {Name: "email"}, {Name: "ssn"}},
		},
	}
	cache := NewQuerySchemaCache(32, clock)
	discSvc := NewQueryDisclosureService(policies, nil, inspector, &fakeTargetRepo{}).
		WithSchemaCache(cache).
		WithRevealGrants(grants, clock)

	ctx7 := withDisclosureRevealCaller(context.Background(), 7)

	// 1. Warm the schema cache with SELECT * -> [id, email, ssn].
	plan1, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT * FROM customers"})
	if err != nil {
		t.Fatalf("warm Preflight: %v", err)
	}
	if inspector.calls != 1 {
		t.Fatalf("inspector.calls = %d, want 1", inspector.calls)
	}
	cols1, rows1, err := discSvc.Apply(plan1, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "email", DatabaseType: "VARCHAR"},
		{Name: "ssn", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "alice@example.com", "123-45-6789"}})
	if err != nil {
		t.Fatalf("warm Apply: %v", err)
	}
	if cols1[1].RevealGrantID != 77 || rows1[0][1] != "alice@example.com" || rows1[0][2] != "[MASKED]" {
		t.Fatalf("warm Apply unexpected: cols=%+v rows=%+v", cols1, rows1)
	}

	// 2. Simulate ALTER TABLE reordering masked columns with UNCHANGED width: [id, ssn, email].
	//    Cache is still warm, so Preflight uses cached [id, email, ssn].
	inspector.detail = &ObjectDetail{
		Columns: []ColumnSummary{{Name: "id"}, {Name: "ssn"}, {Name: "email"}},
	}
	planStale, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT * FROM customers"})
	if err != nil {
		t.Fatalf("cached Preflight: %v", err)
	}
	if inspector.calls != 1 {
		t.Fatalf("expected warm cache hit (inspector.calls=%d, want 1)", inspector.calls)
	}
	// Apply MUST fail closed when executor returns [id, ssn, email], and MUST invalidate cache!
	badCols, badRows, applyErr := discSvc.Apply(planStale, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "ssn", DatabaseType: "VARCHAR"},
		{Name: "email", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "123-45-6789", "alice@example.com"}})
	if !errors.Is(applyErr, ErrQueryDisclosureBlocked) {
		t.Fatalf("reordered wildcard Apply err = %v, want ErrQueryDisclosureBlocked", applyErr)
	}
	if badCols != nil || badRows != nil {
		t.Fatalf("failed Apply must not return columns/rows: cols=%+v rows=%+v", badCols, badRows)
	}

	// Next Preflight must miss invalidated cache and inspect live [id, ssn, email].
	planFresh, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT * FROM customers"})
	if err != nil {
		t.Fatalf("post-invalidation Preflight: %v", err)
	}
	if inspector.calls != 2 {
		t.Fatalf("expected cache miss after invalidation (inspector.calls=%d, want 2)", inspector.calls)
	}
	colsFresh, rowsFresh, err := discSvc.Apply(planFresh, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "ssn", DatabaseType: "VARCHAR"},
		{Name: "email", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "123-45-6789", "alice@example.com"}})
	if err != nil {
		t.Fatalf("post-invalidation Apply: %v", err)
	}
	if colsFresh[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || colsFresh[1].RevealGrantID != 0 || rowsFresh[0][1] != "[MASKED]" {
		t.Fatalf("ssn at index 1 must stay masked: col=%+v val=%v", colsFresh[1], rowsFresh[0][1])
	}
	if colsFresh[2].DisplayMode != model.ResultDisclosureRawCopyAllowed || colsFresh[2].RevealGrantID != 77 || rowsFresh[0][2] != "alice@example.com" {
		t.Fatalf("email at index 2 must be revealed: col=%+v val=%v", colsFresh[2], rowsFresh[0][2])
	}

	// 3. Simulate same-width column replacement ([id, ssn, email] -> [id, tax_id, email]) where tax_id has no policy.
	inspector.detail = &ObjectDetail{
		Columns: []ColumnSummary{{Name: "id"}, {Name: "tax_id"}, {Name: "email"}},
	}
	planStale2, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT * FROM customers"})
	if err != nil {
		t.Fatalf("cached Preflight before replacement: %v", err)
	}
	if _, _, err := discSvc.Apply(planStale2, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "tax_id", DatabaseType: "VARCHAR"},
		{Name: "email", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "TAX-99", "alice@example.com"}}); !errors.Is(err, ErrQueryDisclosureBlocked) {
		t.Fatalf("replaced wildcard Apply err = %v, want ErrQueryDisclosureBlocked", err)
	}
	// Cache invalidated: next Preflight re-inspects and blocks unconfigured tax_id.
	if _, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT * FROM customers"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
		t.Fatalf("post-replacement Preflight err = %v, want ErrQueryDisclosureBlocked", err)
	}
	if inspector.calls != 3 {
		t.Fatalf("expected cache miss on replacement retry (inspector.calls=%d, want 3)", inspector.calls)
	}

	// 4. Added column (width change) also fails closed and invalidates cache.
	discSvc.InvalidateTargetSchemaCache(9001)
	inspector.detail = &ObjectDetail{
		Columns: []ColumnSummary{{Name: "id"}, {Name: "email"}, {Name: "ssn"}},
	}
	planWidth, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT * FROM customers"})
	if err != nil {
		t.Fatalf("Preflight before width change: %v", err)
	}
	if _, _, err := discSvc.Apply(planWidth, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "email", DatabaseType: "VARCHAR"},
		{Name: "ssn", DatabaseType: "VARCHAR"},
		{Name: "extra", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "alice@example.com", "123-45-6789", "x"}}); !errors.Is(err, ErrQueryDisclosureBlocked) {
		t.Fatalf("added column Apply err = %v, want ErrQueryDisclosureBlocked", err)
	}
	// Verify cache was invalidated by step 4 (step 5 re-warms cache with [id, email, ssn]).
	callsAfterWidthDrift := inspector.calls

	// 5. Explicit projections & aliases are preserved without false positives.
	planAlias, err := discSvc.Preflight(ctx7, testResolverDSN, 9001, GuardedQuery{OriginalStatement: "SELECT id, email AS contact_email, ssn AS social FROM customers"})
	if err != nil {
		t.Fatalf("explicit alias Preflight: %v", err)
	}
	if inspector.calls != callsAfterWidthDrift+1 {
		t.Fatalf("expected cache miss after width-change invalidation (calls=%d, want %d)", inspector.calls, callsAfterWidthDrift+1)
	}
	colsAlias, rowsAlias, err := discSvc.Apply(planAlias, []model.QueryResultColumn{
		{Name: "id", DatabaseType: "BIGINT"},
		{Name: "contact_email", DatabaseType: "VARCHAR"},
		{Name: "social", DatabaseType: "VARCHAR"},
	}, [][]any{{int64(1), "alice@example.com", "123-45-6789"}})
	if err != nil {
		t.Fatalf("explicit alias Apply must succeed without false positive: %v", err)
	}
	if colsAlias[1].Name != "contact_email" || colsAlias[1].SourceColumn != "email" || rowsAlias[0][1] != "alice@example.com" || rowsAlias[0][2] != "[MASKED]" {
		t.Fatalf("explicit alias result unexpected: cols=%+v rows=%+v", colsAlias, rowsAlias)
	}

	// 6. Full QueryExecutionService.Execute regression: warmed cache + same-width reordered wildcard
	//    delivers NO rows and records NO successful reveal grant audit.
	execRepo := &fakeExecRepo{
		credentials: map[uint64]model.QueryCredentialMetadata{
			9001: {
				ResourceID:        9001,
				Engine:            "mysql",
				CredentialRef:     "SANDBOX_RO",
				Enabled:           true,
				EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments,
			},
		},
	}
	executor := &fakeExecutor{
		result: QueryDatabaseResult{
			Columns: []model.QueryResultColumn{
				{Name: "id", DatabaseType: "BIGINT"},
				{Name: "ssn", DatabaseType: "VARCHAR"},
				{Name: "email", DatabaseType: "VARCHAR"},
			},
			Rows:          [][]any{{int64(1), "123-45-6789", "alice@example.com"}},
			CellTruncated: [][]bool{{false, false, false}},
			RowCount:      1,
		},
	}
	execSvc := NewQueryExecutionService(
		fakeTargetRepo{targets: []model.QueryTarget{mysqlTarget("Development")}},
		execRepo,
		&fakeResolver{dsn: testResolverDSN},
		executor,
		NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		clock,
		inspector,
		discSvc,
	).WithDisclosureRevealGrants(grants)

	// Cache currently holds [id, email, ssn]; executor returns reordered [id, ssn, email].
	resp, execErr := execSvc.Execute(context.Background(), model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 7}, 9001, model.QueryExecuteRequest{
		Statement:    "SELECT * FROM customers",
		Capabilities: []string{CapabilityCellTruncated},
	})
	if execErr == nil {
		t.Fatalf("Execute with reordered wildcard columns must fail closed, got resp=%+v", resp)
	}
	if len(resp.Rows) != 0 || len(resp.Columns) != 0 {
		t.Fatalf("failed Execute must deliver no rows/columns: %+v", resp)
	}
	if len(execRepo.pairCalls) != 1 {
		t.Fatalf("pairCalls = %d, want 1 terminal failure record", len(execRepo.pairCalls))
	}
	lastCall := execRepo.pairCalls[0]
	if lastCall.rec.Status == model.QueryExecutionSuccess || len(lastCall.rec.RevealGrantIDs) != 0 {
		t.Fatalf("failed drift attempt must not record success or revealGrantIds: status=%s grantIDs=%v", lastCall.rec.Status, lastCall.rec.RevealGrantIDs)
	}
}

func TestV1170PersonalTokenListRestrictedToTargetAccess(t *testing.T) {
	clock := &fakeQueryAccessClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	store := newFakeRevealAccessStore()
	audit := &fakeQueryAccessAuditWriter{}
	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "orders", Schema: "", Object: "customers", Column: "email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	svc := NewQueryAccessRequestService(store, audit, clock).WithDisclosurePolicyReader(policies)
	editor := AuthenticatedUser{ID: 7, Role: "editor", Email: "editor@example.com"}

	// Create an older target_access, then newer export_exception and disclosure_reveal rows for user 7.
	ta, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 22,
		DatabaseName: "orders", Reason: "access", RequestedDurationMinutes: 60,
	})
	if err != nil {
		t.Fatalf("Submit target_access: %v", err)
	}
	if _, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind: model.QueryAccessRequestKindExportException, TargetResourceID: 22,
		DatabaseName: "orders", Reason: "export", RequestedDurationMinutes: 60,
	}); err != nil {
		t.Fatalf("Submit export_exception: %v", err)
	}
	if _, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind: model.QueryAccessRequestKindDisclosureReveal, TargetResourceID: 23,
		DatabaseName: "orders", ObjectName: "customers", ColumnName: "email",
		Reason: "reveal", RequestedDurationMinutes: 15,
	}); err != nil {
		t.Fatalf("Submit disclosure_reveal: %v", err)
	}

	personalCtx := WithPersonalMachineCaller(context.Background(), 7, 99)

	// 1. Implicit personal list forces Kind=target_access into the repository filter BEFORE SQL LIMIT.
	items, err := svc.List(personalCtx, editor, model.QueryAccessRequestListFilter{})
	if err != nil {
		t.Fatalf("personal List unfiltered: %v", err)
	}
	if store.lastListFilter.Kind != model.QueryAccessRequestKindTargetAccess {
		t.Fatalf("store.lastListFilter.Kind = %q, want target_access pushed into SQL filter before LIMIT", store.lastListFilter.Kind)
	}
	if len(items) != 1 || items[0].ID != ta.ID || items[0].Kind != model.QueryAccessRequestKindTargetAccess {
		t.Fatalf("personal List unfiltered = %+v, want only target_access #%d", items, ta.ID)
	}

	// 2. Explicit kind=disclosure_reveal and kind=export_exception return ErrMachineScopeDenied.
	for _, disallowed := range []model.QueryAccessRequestKind{
		model.QueryAccessRequestKindDisclosureReveal,
		model.QueryAccessRequestKindExportException,
	} {
		if _, err := svc.List(personalCtx, editor, model.QueryAccessRequestListFilter{Kind: disallowed}); !errors.Is(err, ErrMachineScopeDenied) {
			t.Fatalf("personal List(kind=%s) err = %v, want ErrMachineScopeDenied", disallowed, err)
		}
	}

	// 3. Explicit kind=target_access succeeds.
	itemsExplicit, err := svc.List(personalCtx, editor, model.QueryAccessRequestListFilter{Kind: model.QueryAccessRequestKindTargetAccess})
	if err != nil || len(itemsExplicit) != 1 || itemsExplicit[0].ID != ta.ID {
		t.Fatalf("personal List(kind=target_access) = %+v err=%v", itemsExplicit, err)
	}

	// 4. Human session for the same owner still sees all 3 request kinds.
	humanItems, err := svc.List(context.Background(), editor, model.QueryAccessRequestListFilter{})
	if err != nil || len(humanItems) != 3 {
		t.Fatalf("human List unfiltered = %d err=%v, want 3", len(humanItems), err)
	}
}

func TestV1170SourceDatabaseProvenance(t *testing.T) {
	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "archive", Schema: "", Object: "customers", Column: "email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "shop", Schema: "", Object: "customers", Column: "email"}:    {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	inspector := &fakeSchemaInspector{
		detail: &ObjectDetail{
			Columns: []ColumnSummary{{Name: "email"}},
		},
	}
	svc := NewQueryDisclosureService(policies, nil, inspector, &fakeTargetRepo{})
	const shopDSN = "ro:pass@tcp(127.0.0.1:3306)/shop"

	// 1. Cross-database qualified query executed under shop emits sourceDatabase="archive".
	planCross, err := svc.Preflight(context.Background(), shopDSN, 10, GuardedQuery{
		OriginalStatement: "SELECT email FROM archive.customers",
	})
	if err != nil {
		t.Fatalf("Preflight cross-DB: %v", err)
	}
	colsCross, _, err := svc.Apply(planCross, []model.QueryResultColumn{{Name: "email", DatabaseType: "VARCHAR"}}, [][]any{{"a@example.com"}})
	if err != nil {
		t.Fatalf("Apply cross-DB: %v", err)
	}
	if colsCross[0].SourceDatabase != "archive" || colsCross[0].SourceTable != "customers" || colsCross[0].SourceColumn != "email" {
		t.Fatalf("cross-DB provenance = %+v, want archive.customers.email", colsCross[0])
	}
	rawJSON, err := json.Marshal(colsCross[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"sourceDatabase":"archive"`) {
		t.Fatalf("QueryResultColumn JSON missing sourceDatabase: %s", rawJSON)
	}

	// 2. Unqualified query executed under shop falls back to execution database "shop".
	planLocal, err := svc.Preflight(context.Background(), shopDSN, 10, GuardedQuery{
		OriginalStatement: "SELECT email FROM customers",
	})
	if err != nil {
		t.Fatalf("Preflight local DB: %v", err)
	}
	colsLocal, _, err := svc.Apply(planLocal, []model.QueryResultColumn{{Name: "email", DatabaseType: "VARCHAR"}}, [][]any{{"a@example.com"}})
	if err != nil {
		t.Fatalf("Apply local DB: %v", err)
	}
	if colsLocal[0].SourceDatabase != "shop" || colsLocal[0].SourceTable != "customers" || colsLocal[0].SourceColumn != "email" {
		t.Fatalf("local DB provenance = %+v, want shop.customers.email", colsLocal[0])
	}

	// 3. PostgreSQL single-source vs multi-source provenance includes sourceDatabase on public columns.
	pgPolicies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "discdb", Schema: "sales", Object: "customers", Column: "email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "discdb", Schema: "sales", Object: "customers", Column: "ssn"}:   {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	rw := &pgsql.RewriteResult{
		SourceCatalog: map[pgsql.SourceOccurrenceID]pgsql.SourceOccurrence{
			1: {ID: 1, Kind: pgsql.SourceEntityRangeVar, RefID: 10, HasRefID: true},
		},
		PublicProofs: []pgsql.PublicColumnProof{
			{Resolution: pgsql.ProofComplete, Dependencies: []pgsql.SourceRef{{Occurrence: 1, Slot: pgsql.SourceSlot{Kind: pgsql.SourceSlotColumn, Ordinal: 0}}}},
			{Resolution: pgsql.ProofComplete, Dependencies: []pgsql.SourceRef{
				{Occurrence: 1, Slot: pgsql.SourceSlot{Kind: pgsql.SourceSlotColumn, Ordinal: 0}},
				{Occurrence: 1, Slot: pgsql.SourceSlot{Kind: pgsql.SourceSlotColumn, Ordinal: 1}},
			}},
		},
	}
	bind := &PGBindResult{
		Refs: map[pgsql.RefID]*PGBoundRef{
			10: {TouchConfirmed: true, Schema: "sales", CatalogName: "customers", Columns: []pgsql.ColumnMetadata{{Name: "email"}, {Name: "ssn"}}},
		},
	}
	pgPlan, err := resolvePGDisclosurePlanWithGrants(context.Background(), pgPolicies, nil, 0, nil, 55, "discdb", rw, bind)
	if err != nil {
		t.Fatalf("resolvePGDisclosurePlanWithGrants: %v", err)
	}
	disclosed, err := applyPGDisclosure(pgPlan, &PGVerifiedResult{
		Columns: []PGResultColumn{{Name: "email", DatabaseType: "text"}, {Name: "combined", DatabaseType: "text"}},
	})
	if err != nil {
		t.Fatalf("applyPGDisclosure: %v", err)
	}
	pubCols := pgPublicColumns(disclosed.Columns)
	if pubCols[0].SourceDatabase != "discdb" || pubCols[0].SourceSchema != "sales" || pubCols[0].SourceTable != "customers" || pubCols[0].SourceColumn != "email" {
		t.Fatalf("PG single-source provenance = %+v", pubCols[0])
	}
	if pubCols[1].SourceDatabase != "" || pubCols[1].SourceTable != "" || pubCols[1].SourceColumn != "" {
		t.Fatalf("PG multi-source provenance must remain empty: %+v", pubCols[1])
	}
}
