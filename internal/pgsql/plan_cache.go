package pgsql

import (
	"container/list"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/proto"
)

const (
	defaultGuardCacheCapacity   = 512
	defaultRewriteCacheCapacity = 512
)

var (
	wazeroInitOnce  sync.Once
	wazeroInitErr   error
	wazeroInitReady atomic.Bool
)

// IsInitialized reports whether the embedded wazero pg_query WASM module has
// been compiled in this process. Default-closed deployments without PostgreSQL
// HTTP entries leave it false until a PostgreSQL parser call actually runs.
func IsInitialized() bool {
	return wazeroInitReady.Load()
}

// EnsureInitialized compiles the shared wazero libpg_query WASM runtime once
// process-wide so downstream packages (e.g. internal/sqllint) reuse the exact
// single-threaded initialization barrier without duplicate compilation races.
func EnsureInitialized() error {
	return ensureWazeroInitialized()
}

// ensureWazeroInitialized performs one single-threaded pg_query Parse+Deparse
// before any concurrent WASM runtime usage so wazero compiles the shared
// libpg_query module once, then returns the transient compiler IR heap to the OS.
func ensureWazeroInitialized() error {
	wazeroInitOnce.Do(func() {
		tree, err := pgquery.Parse("select 1")
		if err != nil {
			wazeroInitErr = err
			return
		}
		_, wazeroInitErr = pgquery.Deparse(tree)
		if wazeroInitErr == nil {
			wazeroInitReady.Store(true)
		}
		// Compiling the embedded libpg_query WASM module transiently allocates
		// ~200+ MiB of compiler IR on the Go heap, while the steady-state live
		// heap is much smaller. Return dead compiler scratch pages to the OS
		// immediately instead of retaining them idle.
		debug.FreeOSMemory()
	})
	return wazeroInitErr
}

// Prewarm compiles and instantiates the wazero-backed pg_query runtime across
// workers concurrent goroutines so the first real user queries avoid cold-start
// compilation and concurrent WASM instantiation stalls.
func Prewarm(workers int) error {
	if err := ensureWazeroInitialized(); err != nil {
		return err
	}
	if workers < 1 {
		workers = 1
	}
	if workers > 8 {
		workers = 8
	}
	if workers == 1 {
		return nil
	}
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			tree, err := pgquery.Parse("select 1")
			if err != nil {
				errs[idx] = err
				return
			}
			if _, err := pgquery.Deparse(tree); err != nil {
				errs[idx] = err
			}
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

type guardCacheEntry struct {
	statement   string
	tree        *pg.ParseResult
	refs        []RangeVarRef
	fingerprint [32]byte
}

type lruGuardCache struct {
	mu       sync.Mutex
	capacity int
	ll       *list.List
	items    map[string]*list.Element
}

func newLRUGuardCache(capacity int) *lruGuardCache {
	return &lruGuardCache{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[string]*list.Element, capacity),
	}
}

func (c *lruGuardCache) get(statement string) (*GuardResult, bool) {
	c.mu.Lock()
	el, ok := c.items[statement]
	if !ok {
		c.mu.Unlock()
		return nil, false
	}
	c.ll.MoveToFront(el)
	entry := el.Value.(*guardCacheEntry)
	c.mu.Unlock()

	clonedTree := proto.Clone(entry.tree).(*pg.ParseResult)
	return &GuardResult{
		Tree:        clonedTree,
		Stmt:        clonedTree.Stmts[0].Stmt.GetSelectStmt(),
		Refs:        cloneRangeVarRefs(entry.refs),
		statement:   entry.statement,
		fingerprint: entry.fingerprint,
	}, true
}

func (c *lruGuardCache) put(gr *GuardResult) {
	entry := &guardCacheEntry{
		statement:   gr.statement,
		tree:        proto.Clone(gr.Tree).(*pg.ParseResult),
		refs:        cloneRangeVarRefs(gr.Refs),
		fingerprint: gr.fingerprint,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[gr.statement]; ok {
		el.Value = entry
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(entry)
	c.items[gr.statement] = el
	if c.ll.Len() > c.capacity {
		back := c.ll.Back()
		if back != nil {
			evicted := back.Value.(*guardCacheEntry)
			delete(c.items, evicted.statement)
			c.ll.Remove(back)
		}
	}
}

func (c *lruGuardCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	clear(c.items)
}

type rewritePlanKey struct {
	statement    string
	pinnedSchema string
	hasMetaRes   bool
	hasOpts      bool
	page         int
	pageSize     int
	maxRows      int
}

type resolvedRelCols struct {
	schema string
	name   string
	cols   []string
}

type resolvedRelMeta struct {
	schema string
	name   string
	meta   []ColumnMetadata
}

type resolvedCommonType struct {
	leftOID   uint32
	rightOID  uint32
	commonOID uint32
}

type resolverSnapshot struct {
	cols        []resolvedRelCols
	meta        []resolvedRelMeta
	commonTypes []resolvedCommonType
}

type cachedRewritePlan struct {
	key      rewritePlanKey
	snapshot resolverSnapshot
	result   *RewriteResult
	win      PageWindow
}

type lruRewritePlanCache struct {
	mu       sync.Mutex
	capacity int
	ll       *list.List
	items    map[rewritePlanKey]*list.Element
}

func newLRURewritePlanCache(capacity int) *lruRewritePlanCache {
	return &lruRewritePlanCache{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[rewritePlanKey]*list.Element, capacity),
	}
}

func (c *lruRewritePlanCache) get(key rewritePlanKey, res ColumnResolver) (*RewriteResult, PageWindow, bool) {
	c.mu.Lock()
	el, ok := c.items[key]
	if !ok {
		c.mu.Unlock()
		return nil, PageWindow{}, false
	}
	c.ll.MoveToFront(el)
	entry := el.Value.(*cachedRewritePlan)
	c.mu.Unlock()

	// Verify live bound relation columns, metadata (OID/attnum/type), and
	// common types match the compiled plan bit-for-bit so any DDL change
	// invalidates immediately and fails closed.
	for _, rc := range entry.snapshot.cols {
		if res == nil {
			return nil, PageWindow{}, false
		}
		liveCols, err := res.Columns(rc.schema, rc.name)
		if err != nil || !slices.Equal(liveCols, rc.cols) {
			return nil, PageWindow{}, false
		}
	}
	if len(entry.snapshot.meta) > 0 || len(entry.snapshot.commonTypes) > 0 {
		metaRes, ok := res.(ColumnMetadataResolver)
		if !ok {
			return nil, PageWindow{}, false
		}
		for _, rm := range entry.snapshot.meta {
			liveMeta, err := metaRes.ColumnMetadata(rm.schema, rm.name)
			if err != nil || !slices.Equal(liveMeta, rm.meta) {
				return nil, PageWindow{}, false
			}
		}
		for _, ct := range entry.snapshot.commonTypes {
			liveCommon, err := metaRes.CommonType(ct.leftOID, ct.rightOID)
			if err != nil || liveCommon != ct.commonOID {
				return nil, PageWindow{}, false
			}
		}
	}
	return cloneRewriteResult(entry.result), entry.win, true
}

func (c *lruRewritePlanCache) put(key rewritePlanKey, snap resolverSnapshot, result *RewriteResult, win PageWindow) {
	entry := &cachedRewritePlan{
		key:      key,
		snapshot: snap,
		result:   cloneRewriteResult(result),
		win:      win,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value = entry
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(entry)
	c.items[key] = el
	if c.ll.Len() > c.capacity {
		back := c.ll.Back()
		if back != nil {
			evicted := back.Value.(*cachedRewritePlan)
			delete(c.items, evicted.key)
			c.ll.Remove(back)
		}
	}
}

func (c *lruRewritePlanCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	clear(c.items)
}

type resolverRecorder struct {
	seenCols   map[[2]string]struct{}
	seenMeta   map[[2]string]struct{}
	seenCommon map[[2]uint32]struct{}
	snap       resolverSnapshot
}

func newResolverRecorder() *resolverRecorder {
	return &resolverRecorder{
		seenCols:   make(map[[2]string]struct{}),
		seenMeta:   make(map[[2]string]struct{}),
		seenCommon: make(map[[2]uint32]struct{}),
	}
}

func (r *resolverRecorder) recordCols(schema, name string, cols []string) {
	k := [2]string{schema, name}
	if _, ok := r.seenCols[k]; ok {
		return
	}
	r.seenCols[k] = struct{}{}
	r.snap.cols = append(r.snap.cols, resolvedRelCols{
		schema: schema,
		name:   name,
		cols:   slices.Clone(cols),
	})
}

func (r *resolverRecorder) recordMeta(schema, name string, meta []ColumnMetadata) {
	k := [2]string{schema, name}
	if _, ok := r.seenMeta[k]; ok {
		return
	}
	r.seenMeta[k] = struct{}{}
	r.snap.meta = append(r.snap.meta, resolvedRelMeta{
		schema: schema,
		name:   name,
		meta:   slices.Clone(meta),
	})
}

func (r *resolverRecorder) recordCommon(leftOID, rightOID, commonOID uint32) {
	k := [2]uint32{leftOID, rightOID}
	if _, ok := r.seenCommon[k]; ok {
		return
	}
	r.seenCommon[k] = struct{}{}
	r.snap.commonTypes = append(r.snap.commonTypes, resolvedCommonType{
		leftOID:   leftOID,
		rightOID:  rightOID,
		commonOID: commonOID,
	})
}

type recordingColumnResolver struct {
	inner ColumnResolver
	rec   *resolverRecorder
}

func (r *recordingColumnResolver) Columns(schema, name string) ([]string, error) {
	cols, err := r.inner.Columns(schema, name)
	if err == nil {
		r.rec.recordCols(schema, name, cols)
	}
	return cols, err
}

type recordingMetadataResolver struct {
	recordingColumnResolver
	metaInner ColumnMetadataResolver
}

func (r *recordingMetadataResolver) ColumnMetadata(schema, name string) ([]ColumnMetadata, error) {
	meta, err := r.metaInner.ColumnMetadata(schema, name)
	if err == nil {
		r.rec.recordMeta(schema, name, meta)
	}
	return meta, err
}

func (r *recordingMetadataResolver) CommonType(leftOID, rightOID uint32) (uint32, error) {
	commonOID, err := r.metaInner.CommonType(leftOID, rightOID)
	if err == nil {
		r.rec.recordCommon(leftOID, rightOID, commonOID)
	}
	return commonOID, err
}

// wrapResolverForRecording preserves the exact optional interface set of res
// (specifically whether it implements ColumnMetadataResolver) while recording
// every consulted column/metadata/common-type lookup.
func wrapResolverForRecording(res ColumnResolver) (ColumnResolver, *resolverRecorder, bool) {
	rec := newResolverRecorder()
	if res == nil {
		return nil, rec, false
	}
	if metaRes, ok := res.(ColumnMetadataResolver); ok {
		return &recordingMetadataResolver{
			recordingColumnResolver: recordingColumnResolver{inner: res, rec: rec},
			metaInner:               metaRes,
		}, rec, true
	}
	return &recordingColumnResolver{inner: res, rec: rec}, rec, false
}

func cloneRangeVarRefs(src []RangeVarRef) []RangeVarRef {
	if src == nil {
		return nil
	}
	out := make([]RangeVarRef, len(src))
	for i, r := range src {
		r.Path = slices.Clone(r.Path)
		out[i] = r
	}
	return out
}

func cloneRewriteResult(src *RewriteResult) *RewriteResult {
	if src == nil {
		return nil
	}
	out := &RewriteResult{
		SQL:              src.SQL,
		WitnessPositions: slices.Clone(src.WitnessPositions),
		Public:           slices.Clone(src.Public),
		Refs:             cloneRangeVarRefs(src.Refs),
		Qualified:        src.Qualified,
	}
	if src.Witnesses != nil {
		out.Witnesses = make([]WitnessRecord, len(src.Witnesses))
		for i, w := range src.Witnesses {
			w.CoveredSources = slices.Clone(w.CoveredSources)
			out.Witnesses[i] = w
		}
	}
	if src.PublicProofs != nil {
		out.PublicProofs = make([]PublicColumnProof, len(src.PublicProofs))
		for i, p := range src.PublicProofs {
			p.Dependencies = slices.Clone(p.Dependencies)
			out.PublicProofs[i] = p
		}
	}
	if src.SourceCatalog != nil {
		out.SourceCatalog = make(map[SourceOccurrenceID]SourceOccurrence, len(src.SourceCatalog))
		for k, v := range src.SourceCatalog {
			out.SourceCatalog[k] = v
		}
	}
	return out
}

var (
	defaultGuardCache   = newLRUGuardCache(defaultGuardCacheCapacity)
	defaultRewriteCache = newLRURewritePlanCache(defaultRewriteCacheCapacity)
)
