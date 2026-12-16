package pgsql

import (
	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/proto"
)

// ExportRowWindow describes the server-enforced row cap applied to a governed
// PostgreSQL data export SELECT statement.
type ExportRowWindow struct {
	RowLimit      int64 // maximum rows delivered to the export archive
	FetchCount    int64 // LIMIT injected into SQL (RowLimit+1 when budget-limited to detect truncation)
	BudgetLimited bool  // true when user statement had no LIMIT or a LIMIT exceeding maxRows
}

// CapExportRowsPG validates the root LIMIT/OFFSET form on tree and injects a
// server-side LIMIT bounded by maxRows (+1 sentinel row when budget-limited so
// truncation is detected without scanning an unbounded table).
func CapExportRowsPG(tree *pg.ParseResult, maxRows int) (ExportRowWindow, error) {
	if maxRows <= 0 {
		return ExportRowWindow{}, &RejectError{Code: "validation_failed", Message: "pgsql: invalid export maxRows"}
	}
	if tree == nil || len(tree.GetStmts()) != 1 {
		return ExportRowWindow{}, &RejectError{Code: "query_not_allowed", Message: "pgsql: expected a single SELECT statement"}
	}
	sel := tree.GetStmts()[0].GetStmt().GetSelectStmt()
	if sel == nil {
		return ExportRowWindow{}, &RejectError{Code: "query_not_allowed", Message: "pgsql: expected a single SELECT statement"}
	}
	switch sel.GetLimitOption() {
	case pg.LimitOption_LIMIT_OPTION_UNDEFINED, pg.LimitOption_LIMIT_OPTION_DEFAULT, pg.LimitOption_LIMIT_OPTION_COUNT:
	default:
		return ExportRowWindow{}, &RejectError{Code: "unsupported_limit_offset_form", Message: "pgsql: unsupported LIMIT/OFFSET form"}
	}
	limit, limNull, err := limitConstInt(sel.GetLimitCount(), true)
	if err != nil {
		return ExportRowWindow{}, err
	}
	unbounded := sel.GetLimitCount() == nil || limNull
	offset, _, err := limitConstInt(sel.GetLimitOffset(), false)
	if err != nil {
		return ExportRowWindow{}, err
	}

	budget := int64(maxRows)
	win := ExportRowWindow{
		RowLimit:      budget,
		FetchCount:    budget + 1,
		BudgetLimited: unbounded || limit > budget,
	}
	if !unbounded && limit <= budget {
		win.RowLimit = limit
		win.FetchCount = limit
	}
	sel.LimitOption = pg.LimitOption_LIMIT_OPTION_COUNT
	sel.LimitCount = pageConstInt64(win.FetchCount)
	if offset == 0 {
		sel.LimitOffset = nil
	} else {
		sel.LimitOffset = pageConstInt64(offset)
	}
	return win, nil
}

// RewriteFromGuardCapped rewrites a previously guarded PostgreSQL SELECT with
// canonical schema qualification, an export row cap, and witness injection.
func RewriteFromGuardCapped(statement, pinnedSchema string, gr *GuardResult, res ColumnResolver, maxRows int) (*RewriteResult, ExportRowWindow, error) {
	if err := validateGuardResult(statement, gr); err != nil {
		return nil, ExportRowWindow{}, err
	}
	params := paramRefNumbers(gr.Tree)
	qualified, err := QualifyEntities(statement, pinnedSchema, gr.Refs)
	if err != nil {
		return nil, ExportRowWindow{}, err
	}
	reTree := proto.Clone(gr.Tree).(*pg.ParseResult)
	if err := qualifyASTInPlace(reTree, gr.Refs, pinnedSchema); err != nil {
		return nil, ExportRowWindow{}, err
	}
	if err := requireSameParamSet(params, reTree); err != nil {
		return nil, ExportRowWindow{}, err
	}
	byNode, err := mapCanonicalRefs(gr.Refs, reTree, pinnedSchema)
	if err != nil {
		return nil, ExportRowWindow{}, err
	}
	win, err := CapExportRowsPG(reTree, maxRows)
	if err != nil {
		return nil, ExportRowWindow{}, err
	}
	inj, err := injectWitnesses(reTree, res, gr.Refs, byNode)
	if err != nil {
		return nil, ExportRowWindow{}, err
	}
	if err := requireSameParamSet(params, inj.Tree); err != nil {
		return nil, ExportRowWindow{}, err
	}
	deparsed, err := deparseTree(inj.Tree)
	if err != nil {
		return nil, ExportRowWindow{}, &RejectError{Code: "query_not_allowed", Message: "pgsql: injected export rewrite failed to deparse"}
	}
	verify, err := pgquery.Parse(deparsed)
	if err != nil || len(verify.GetStmts()) != 1 {
		return nil, ExportRowWindow{}, &RejectError{Code: "query_not_allowed", Message: "pgsql: injected export rewrite failed to reparse"}
	}
	if err := requireSameParamSet(params, verify); err != nil {
		return nil, ExportRowWindow{}, err
	}
	return &RewriteResult{
		SQL:              deparsed,
		Witnesses:        inj.Witnesses,
		WitnessPositions: inj.WitnessPositions,
		Public:           inj.Public,
		PublicProofs:     inj.PublicProofs,
		SourceCatalog:    inj.SourceCatalog,
		Refs:             gr.Refs,
		Qualified:        qualified,
	}, win, nil
}
