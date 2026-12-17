package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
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
