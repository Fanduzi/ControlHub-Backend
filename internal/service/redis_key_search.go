package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

const (
	redisScanCount       = "64"
	redisScanRounds      = 8
	redisScanMaxKeys     = 50
	redisTreeMaxKeysCap  = 100
	redisScanReplyKeys   = 512
	redisScanKeyMaxBytes = 128
	auditRedisKeySearch  = "query.schema.redis_keys.searched"
)

var redisSimpleTypeWord = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// RedisKeySearchResult exposes only approved key names and whether another
// Redis reply, or more of the current reply, could remain unread.
type RedisKeySearchResult struct {
	Keys      []string `json:"keys"`
	Truncated bool     `json:"truncated"`
}

// RedisKeyTreeRequest configures bounded prefix-tree browsing on a Redis target.
type RedisKeyTreeRequest struct {
	Prefix    string
	Delimiter string
	Cursor    string
	MaxKeys   int
}

// RedisKeyTreeFolder represents one delimiter-grouped prefix folder or a
// scope-safe virtual root folder synthesized from approved searchPrefixes.
type RedisKeyTreeFolder struct {
	Prefix   string `json:"prefix"`
	Name     string `json:"name"`
	KeyCount *int   `json:"keyCount"`
	Virtual  bool   `json:"virtual"`
}

// RedisKeyTreeLeaf represents one key directly under the requested prefix with
// pipelined TYPE and TTL metadata (never key values) and optional
// caller-approved read-only command authority for that exact key.
type RedisKeyTreeLeaf struct {
	Key              string   `json:"key"`
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	TTLSeconds       *int64   `json:"ttlSeconds"`
	AllowedCommands  []string `json:"allowedCommands,omitempty"`
	DefaultHashField string   `json:"defaultHashField,omitempty"`
}

// RedisKeyTreeResult is the mode=tree response for GET /query-targets/{id}/redis/keys.
type RedisKeyTreeResult struct {
	Mode       string               `json:"mode"`
	Prefix     string               `json:"prefix"`
	Delimiter  string               `json:"delimiter"`
	NextCursor string               `json:"nextCursor"`
	Keys       []string             `json:"keys"`
	Truncated  bool                 `json:"truncated"`
	Folders    []RedisKeyTreeFolder `json:"folders"`
	Leaves     []RedisKeyTreeLeaf   `json:"leaves"`
}

// SearchKeys is an audited metadata read. Value reads still use the ordinary
// execution path, with independent key and field approval.
func (s *RedisWorksheet) SearchKeys(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, pattern string) (RedisKeySearchResult, error) {
	var empty RedisKeySearchResult
	user, err := personalApprovalUser(identity)
	if err != nil {
		return empty, err
	}
	if s == nil || s.execution == nil {
		return empty, ErrQueryNotAllowed
	}
	attempt, cancel := context.WithTimeout(ctx, redisWorksheetTimeout)
	defer cancel()
	target, err := s.execution.findTarget(attempt, targetID)
	if err != nil {
		return empty, err
	}
	if err := requireMFAForProductionTarget(attempt, target); err != nil {
		return empty, err
	}
	if identity.PersonalOwnerID != 0 {
		return readPersonalMetadata(attempt, s.execution, identity, target, auditRedisKeySearch, func(ctx context.Context) (RedisKeySearchResult, error) {
			return s.searchKeys(ctx, user, target, pattern)
		})
	}
	result, err := s.searchKeys(attempt, user, target, pattern)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	outcome := "success"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryRateLimited) {
			outcome = "rejected"
		}
	}
	evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	if err := s.execution.executions.InsertAuditEvent(evidenceCtx, identity.ID, targetID, auditRedisKeySearch, outcome); err != nil {
		return empty, ErrQueryBackendFailure
	}
	if err != nil {
		return empty, err
	}
	return result, nil
}

// SearchKeysTree is an audited metadata read that returns scope-safe virtual
// prefix folders (never running SCAN *) or bounded delimiter-grouped folders
// and leaves enriched with clean-socket pipelined TYPE and TTL metadata.
func (s *RedisWorksheet) SearchKeysTree(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, req RedisKeyTreeRequest) (RedisKeyTreeResult, error) {
	var empty RedisKeyTreeResult
	user, err := personalApprovalUser(identity)
	if err != nil {
		return empty, err
	}
	if s == nil || s.execution == nil {
		return empty, ErrQueryNotAllowed
	}
	attempt, cancel := context.WithTimeout(ctx, redisWorksheetTimeout)
	defer cancel()
	target, err := s.execution.findTarget(attempt, targetID)
	if err != nil {
		return empty, err
	}
	if err := requireMFAForProductionTarget(attempt, target); err != nil {
		return empty, err
	}
	if identity.PersonalOwnerID != 0 {
		return readPersonalMetadata(attempt, s.execution, identity, target, auditRedisKeySearch, func(ctx context.Context) (RedisKeyTreeResult, error) {
			return s.searchKeysTree(ctx, user, target, req)
		})
	}
	result, err := s.searchKeysTree(attempt, user, target, req)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	outcome := "success"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryRateLimited) {
			outcome = "rejected"
		}
	}
	evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	if err := s.execution.executions.InsertAuditEvent(evidenceCtx, identity.ID, targetID, auditRedisKeySearch, outcome); err != nil {
		return empty, ErrQueryBackendFailure
	}
	if err != nil {
		return empty, err
	}
	return result, nil
}

// ParseRedisTreeCursor validates and parses a stateless Redis tree continuation
// cursor formatted as "<scanCursor>" or "<scanCursor>:<skipOffset>", where
// <scanCursor> is a canonical uint64 and <skipOffset> is a canonical positive
// integer in 1..redisScanReplyKeys (512). Empty input normalizes to ("0", 0, "0").
func ParseRedisTreeCursor(raw string) (scanCursor string, skipOffset int, canonical string, err error) {
	if raw == "" {
		return "0", 0, "0", nil
	}
	scanPart := raw
	skipPart := ""
	hasSkip := false
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		scanPart = raw[:idx]
		skipPart = raw[idx+1:]
		hasSkip = true
	}
	parsedCursor, parseErr := strconv.ParseUint(scanPart, 10, 64)
	if parseErr != nil || strconv.FormatUint(parsedCursor, 10) != scanPart {
		return "", 0, "", ErrQueryValidationFailed
	}
	if !hasSkip {
		return scanPart, 0, scanPart, nil
	}
	skip, parseErr := strconv.Atoi(skipPart)
	if parseErr != nil || strconv.Itoa(skip) != skipPart || skip < 1 || skip > redisScanReplyKeys {
		return "", 0, "", ErrQueryValidationFailed
	}
	return scanPart, skip, raw, nil
}

func normalizeRedisTreeRequest(req RedisKeyTreeRequest) (RedisKeyTreeRequest, error) {
	if len(req.Prefix) > redisScanKeyMaxBytes {
		return RedisKeyTreeRequest{}, ErrQueryValidationFailed
	}
	if req.Prefix != "" && !redisKey.MatchString(req.Prefix) {
		return RedisKeyTreeRequest{}, ErrQueryValidationFailed
	}
	delim := req.Delimiter
	if delim == "" {
		delim = ":"
	}
	if delim != ":" && delim != "_" && delim != "-" {
		return RedisKeyTreeRequest{}, ErrQueryValidationFailed
	}
	_, _, cursor, err := ParseRedisTreeCursor(req.Cursor)
	if err != nil {
		return RedisKeyTreeRequest{}, err
	}
	maxKeys := req.MaxKeys
	if maxKeys == 0 {
		maxKeys = redisScanMaxKeys
	}
	if maxKeys < 1 || maxKeys > redisTreeMaxKeysCap {
		return RedisKeyTreeRequest{}, ErrQueryValidationFailed
	}
	return RedisKeyTreeRequest{
		Prefix:    req.Prefix,
		Delimiter: delim,
		Cursor:    cursor,
		MaxKeys:   maxKeys,
	}, nil
}

func (s *RedisWorksheet) searchKeys(ctx context.Context, user uint64, target model.QueryTarget, pattern string) (RedisKeySearchResult, error) {
	var empty RedisKeySearchResult
	a, err := s.approvalContext(ctx, target, user)
	if err != nil {
		return empty, err
	}
	prefix, hasStar := strings.CutSuffix(pattern, "*")
	if !hasStar || !redisKey.MatchString(prefix) {
		return empty, ErrQueryValidationFailed
	}
	if !slices.ContainsFunc(a.SearchPrefixes, func(approved string) bool { return strings.HasPrefix(prefix, approved) }) {
		return empty, ErrQueryNotAllowed
	}
	password, tlsConfig, err := s.binding(ctx, target, a)
	if err != nil {
		return empty, err
	}
	release, ok := s.limiter.acquire(target.ResourceID, user, a.limits)
	if !ok {
		return empty, ErrQueryRateLimited
	}
	defer release()
	return searchRedisKeyNamesPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, prefix)
}

func (s *RedisWorksheet) searchKeysTree(ctx context.Context, user uint64, target model.QueryTarget, req RedisKeyTreeRequest) (RedisKeyTreeResult, error) {
	var empty RedisKeyTreeResult
	norm, err := normalizeRedisTreeRequest(req)
	if err != nil {
		return empty, err
	}
	a, err := s.approvalContext(ctx, target, user)
	if err != nil {
		return empty, err
	}
	approvedPrefixes := sortedDedupRedisStrings(a.SearchPrefixes)
	if len(approvedPrefixes) == 0 {
		return empty, ErrQueryNotAllowed
	}
	password, tlsConfig, err := s.binding(ctx, target, a)
	if err != nil {
		return empty, err
	}
	release, ok := s.limiter.acquire(target.ResourceID, user, a.limits)
	if !ok {
		return empty, ErrQueryRateLimited
	}
	defer release()

	inApprovedScope := norm.Prefix != "" && slices.ContainsFunc(approvedPrefixes, func(approved string) bool {
		return strings.HasPrefix(norm.Prefix, approved)
	})
	if !inApprovedScope {
		matching := make([]string, 0, len(approvedPrefixes))
		for _, approved := range approvedPrefixes {
			if strings.HasPrefix(approved, norm.Prefix) {
				matching = append(matching, approved)
			}
		}
		if len(matching) == 0 {
			return empty, ErrQueryNotAllowed
		}
		// Scope-safe virtual root synthesis: NEVER issues SCAN * to Redis.
		folders := synthesizeRedisVirtualFolders(norm.Prefix, norm.Delimiter, matching)
		return RedisKeyTreeResult{
			Mode:       "tree",
			Prefix:     norm.Prefix,
			Delimiter:  norm.Delimiter,
			NextCursor: "0",
			Keys:       []string{},
			Truncated:  false,
			Folders:    folders,
			Leaves:     []RedisKeyTreeLeaf{},
		}, nil
	}

	result, err := searchRedisKeyTreePooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, norm)
	if err != nil {
		return empty, err
	}
	annotateRedisTreeLeaves(result.Leaves, a)
	return result, nil
}

// annotateRedisTreeLeaves attaches strictly authority-scoped read-only command
// capabilities and a deterministic default approved hash field for each exact
// leaf key based solely on the caller's already-resolved redisApproval.
func annotateRedisTreeLeaves(leaves []RedisKeyTreeLeaf, a redisApproval) {
	for i := range leaves {
		key := leaves[i].Key
		var cmds []string
		var defaultHashField string

		if _, ok := a.Keys[key]; ok {
			cmds = append(cmds, "GET")
		}
		if fields, ok := a.HashFields[key]; ok && len(fields) > 0 {
			if chosen := selectDefaultApprovedHashField(fields); chosen != "" {
				cmds = append(cmds, "HGET")
				defaultHashField = chosen
			}
		}
		if _, ok := a.HashKeys[key]; ok {
			cmds = append(cmds, "HGETALL")
		}
		if _, ok := a.ListKeys[key]; ok {
			cmds = append(cmds, "LRANGE")
		}
		if _, ok := a.SetKeys[key]; ok {
			cmds = append(cmds, "SMEMBERS")
		}
		if _, ok := a.ZSetKeys[key]; ok {
			cmds = append(cmds, "ZRANGE")
		}
		if slices.Contains(a.MetadataKeys, key) {
			cmds = append(cmds, "TTL", "TYPE")
		}

		leaves[i].AllowedCommands = cmds
		leaves[i].DefaultHashField = defaultHashField
	}
}

func selectDefaultApprovedHashField(fields map[string]model.ResultDisclosureMode) string {
	var bestRaw, bestAny string
	for field, mode := range fields {
		if field == "" {
			continue
		}
		if mode == model.ResultDisclosureRawCopyAllowed {
			if bestRaw == "" || field < bestRaw {
				bestRaw = field
			}
		}
		if bestAny == "" || field < bestAny {
			bestAny = field
		}
	}
	if bestRaw != "" {
		return bestRaw
	}
	return bestAny
}

func sortedDedupRedisStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := append([]string(nil), in...)
	slices.Sort(cp)
	return slices.Compact(cp)
}

func synthesizeRedisVirtualFolders(prefix, delimiter string, matching []string) []RedisKeyTreeFolder {
	seen := make(map[string]RedisKeyTreeFolder, len(matching))
	for _, approved := range matching {
		rest := strings.TrimPrefix(approved, prefix)
		if rest == "" {
			continue
		}
		var folderPrefix, name string
		idx := strings.Index(rest, delimiter)
		switch {
		case idx > 0:
			name = rest[:idx]
			folderPrefix = prefix + name + delimiter
		case idx == 0:
			folderPrefix = prefix + delimiter
			name = strings.TrimSuffix(prefix, delimiter)
			if name == "" {
				name = delimiter
			}
		default:
			folderPrefix = prefix + rest
			name = rest
		}
		if _, exists := seen[folderPrefix]; !exists {
			seen[folderPrefix] = RedisKeyTreeFolder{
				Prefix:   folderPrefix,
				Name:     name,
				KeyCount: nil,
				Virtual:  true,
			}
		}
	}
	folders := make([]RedisKeyTreeFolder, 0, len(seen))
	for _, f := range seen {
		folders = append(folders, f)
	}
	slices.SortFunc(folders, func(a, b RedisKeyTreeFolder) int {
		return strings.Compare(a.Prefix, b.Prefix)
	})
	return folders
}

func partitionRedisTreeKeys(prefix, delimiter string, scannedKeys []string) ([]RedisKeyTreeFolder, []RedisKeyTreeLeaf) {
	folderCounts := make(map[string]int)
	folderNames := make(map[string]string)
	leaves := make([]RedisKeyTreeLeaf, 0)
	for _, key := range scannedKeys {
		suffix := strings.TrimPrefix(key, prefix)
		idx := strings.Index(suffix, delimiter)
		if idx >= 0 {
			seg := suffix[:idx]
			folderPrefix := prefix + seg + delimiter
			name := seg
			if name == "" {
				name = delimiter
			}
			folderCounts[folderPrefix]++
			folderNames[folderPrefix] = name
			continue
		}
		leaves = append(leaves, RedisKeyTreeLeaf{
			Key:  key,
			Name: suffix,
			Type: "unknown",
		})
	}
	folders := make([]RedisKeyTreeFolder, 0, len(folderCounts))
	for fp, count := range folderCounts {
		c := count
		folders = append(folders, RedisKeyTreeFolder{
			Prefix:   fp,
			Name:     folderNames[fp],
			KeyCount: &c,
			Virtual:  false,
		})
	}
	slices.SortFunc(folders, func(a, b RedisKeyTreeFolder) int {
		return strings.Compare(a.Prefix, b.Prefix)
	})
	slices.SortFunc(leaves, func(a, b RedisKeyTreeLeaf) int {
		return strings.Compare(a.Key, b.Key)
	})
	return folders, leaves
}

func searchRedisKeyNames(ctx context.Context, address, user, password string, config *tls.Config, prefix string) (RedisKeySearchResult, error) {
	return searchRedisKeyNamesPooled(ctx, nil, address, user, password, nil, config, prefix)
}

func searchRedisKeyNamesPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, prefix string) (RedisKeySearchResult, error) {
	res, err := withRedisWire(ctx, poolCache, address, user, password, caPEM, config, nil, func(wire redisWorksheetWire) (RedisKeySearchResult, bool, bool, error) {
		result, scanErr := wire.scanKeyNames(prefix)
		if scanErr != nil {
			// If SCAN failed on the very first round before receiving any valid
			// reply, allow withRedisWire to retry once on a fresh socket when
			// pooled (scanErr is ErrQueryBackendFailure on dead idle EOF).
			receivedAny := errors.Is(scanErr, ErrQueryNotAllowed)
			return RedisKeySearchResult{}, false, receivedAny, scanErr
		}
		// Truncated SCAN stops reading mid-reply to enforce the frame/key
		// budget; never recycle a socket that may still have unread bytes.
		reusable := !result.Truncated && wire.reader != nil && wire.reader.Buffered() == 0
		return result, reusable, true, nil
	})
	if err != nil {
		if errors.Is(err, ErrQueryNotAllowed) {
			return RedisKeySearchResult{}, err
		}
		return RedisKeySearchResult{}, ErrQueryBackendFailure
	}
	return res, nil
}

func searchRedisKeyTree(ctx context.Context, address, user, password string, config *tls.Config, req RedisKeyTreeRequest) (RedisKeyTreeResult, error) {
	return searchRedisKeyTreePooled(ctx, nil, address, user, password, nil, config, req)
}

type redisTreePhase1Result struct {
	result    RedisKeyTreeResult
	pipelined bool
}

func searchRedisKeyTreePooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, req RedisKeyTreeRequest) (RedisKeyTreeResult, error) {
	phase1, err := withRedisWire(ctx, poolCache, address, user, password, caPEM, config, nil, func(wire redisWorksheetWire) (redisTreePhase1Result, bool, bool, error) {
		scanned, nextCursor, truncated, earlyStop, receivedAny, scanErr := wire.scanKeyNamesBounded(req.Prefix, req.Cursor, req.MaxKeys)
		if scanErr != nil {
			return redisTreePhase1Result{}, false, receivedAny, scanErr
		}
		folders, leaves := partitionRedisTreeKeys(req.Prefix, req.Delimiter, scanned)
		leafKeys := make([]string, len(leaves))
		for i, leaf := range leaves {
			leafKeys[i] = leaf.Key
		}
		out := RedisKeyTreeResult{
			Mode:       "tree",
			Prefix:     req.Prefix,
			Delimiter:  req.Delimiter,
			NextCursor: nextCursor,
			Keys:       leafKeys,
			Truncated:  truncated,
			Folders:    folders,
			Leaves:     leaves,
		}
		cleanAfterScan := !earlyStop && wire.reader != nil && wire.reader.Buffered() == 0
		if len(out.Leaves) == 0 {
			return redisTreePhase1Result{result: out, pipelined: true}, cleanAfterScan, true, nil
		}
		if !cleanAfterScan {
			// SCAN exited early mid-reply or left buffered unread bytes; discard this
			// socket and open a clean wire in Phase 2 before pipelining TYPE/TTL.
			return redisTreePhase1Result{result: out, pipelined: false}, false, true, nil
		}
		if _, pipeErr := wire.pipelineTypeAndTTL(out.Leaves); pipeErr != nil {
			return redisTreePhase1Result{}, false, true, pipeErr
		}
		reusable := wire.reader != nil && wire.reader.Buffered() == 0
		return redisTreePhase1Result{result: out, pipelined: true}, reusable, true, nil
	})
	if err != nil {
		if errors.Is(err, ErrQueryNotAllowed) {
			return RedisKeyTreeResult{}, err
		}
		return RedisKeyTreeResult{}, ErrQueryBackendFailure
	}
	if !phase1.pipelined && len(phase1.result.Leaves) > 0 {
		leaves, pipeErr := withRedisWire(ctx, poolCache, address, user, password, caPEM, config, nil, func(wire redisWorksheetWire) ([]RedisKeyTreeLeaf, bool, bool, error) {
			cp := append([]RedisKeyTreeLeaf(nil), phase1.result.Leaves...)
			receivedAny, err := wire.pipelineTypeAndTTL(cp)
			if err != nil {
				return nil, false, receivedAny, err
			}
			reusable := wire.reader != nil && wire.reader.Buffered() == 0
			return cp, reusable, true, nil
		})
		if pipeErr != nil {
			if errors.Is(pipeErr, ErrQueryNotAllowed) {
				return RedisKeyTreeResult{}, pipeErr
			}
			return RedisKeyTreeResult{}, ErrQueryBackendFailure
		}
		phase1.result.Leaves = leaves
	}
	return phase1.result, nil
}

func (w redisWorksheetWire) scanKeyNames(prefix string) (RedisKeySearchResult, error) {
	keys, _, truncated, _, _, err := w.scanKeyNamesBounded(prefix, "0", redisScanMaxKeys)
	if err != nil {
		return RedisKeySearchResult{}, err
	}
	return RedisKeySearchResult{Keys: keys, Truncated: truncated}, nil
}

func (w redisWorksheetWire) scanKeyNamesBounded(prefix, startCursor string, maxKeys int) (keys []string, nextCursor string, truncated bool, earlyStop bool, receivedAny bool, err error) {
	keys = []string{}
	seen := make(map[string]struct{}, maxKeys)
	cursor, roundSkip, _, parseErr := ParseRedisTreeCursor(startCursor)
	if parseErr != nil {
		return nil, "", false, false, false, ErrQueryValidationFailed
	}
	outCursor := cursor
	for round := 0; round < redisScanRounds; round++ {
		batchStartCursor := cursor
		if err := w.expect("*2", "SCAN", batchStartCursor, "MATCH", prefix+"*", "COUNT", redisScanCount); err != nil {
			if errors.Is(err, ErrQueryNotAllowed) {
				return nil, "", false, false, true, err
			}
			return nil, "", false, false, receivedAny, ErrQueryBackendFailure
		}
		receivedAny = true
		next, err := w.scanBulk(20)
		if err != nil {
			return nil, "", false, false, true, ErrQueryBackendFailure
		}
		value, err := strconv.ParseUint(next, 10, 64)
		if err != nil || strconv.FormatUint(value, 10) != next {
			return nil, "", false, false, true, ErrQueryBackendFailure
		}
		n, err := w.scanLength('*')
		if err != nil {
			return nil, "", false, false, true, err
		}
		// COUNT is a hint. Cap actual decoded frames and stop reading before
		// buffering anything outside the key-name or reply budget. When a batch
		// holds more valid unique keys than the remaining maxKeys budget, emit a
		// resumable "<batchStartCursor>:<offset>" cursor so the next page drains
		// the remainder of this batch before advancing to Redis's next cursor.
		batchSeen := make(map[string]struct{}, min(n, redisScanReplyKeys))
		batchValidUnique := 0
		pausedMidBatch := false
		for i := 0; i < n; i++ {
			if i == redisScanReplyKeys {
				truncated = true
				earlyStop = true
				break
			}
			key, err := w.scanBulk(redisScanKeyMaxBytes)
			if errors.Is(err, ErrQueryResultTooLarge) {
				truncated = true
				earlyStop = true
				break
			}
			if err != nil {
				return nil, "", false, false, true, err
			}
			if !strings.HasPrefix(key, prefix) || !redisKey.MatchString(key) {
				continue
			}
			if _, dup := batchSeen[key]; dup {
				continue
			}
			batchSeen[key] = struct{}{}
			if batchValidUnique < roundSkip {
				batchValidUnique++
				continue
			}
			if _, ok := seen[key]; ok {
				batchValidUnique++
				continue
			}
			if len(keys) == maxKeys {
				truncated = true
				earlyStop = true
				pausedMidBatch = true
				break
			}
			batchValidUnique++
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		if pausedMidBatch {
			outCursor = fmt.Sprintf("%s:%d", batchStartCursor, batchValidUnique)
			break
		}
		cursor = next
		outCursor = next
		roundSkip = 0
		if truncated || cursor == "0" || len(keys) >= maxKeys {
			break
		}
	}
	truncated = truncated || outCursor != "0"
	slices.Sort(keys)
	return keys, outCursor, truncated, earlyStop, receivedAny, nil
}

// pipelineTypeAndTTL writes TYPE and TTL for every leaf in a single flushed
// pipeline batch and reads 2*len(leaves) replies in strict order. Individual
// -NOPERM replies degrade gracefully to type="unknown" / ttlSeconds=nil, while
// framing or transport errors fail closed with ErrQueryBackendFailure.
func (w redisWorksheetWire) pipelineTypeAndTTL(leaves []RedisKeyTreeLeaf) (bool, error) {
	if len(leaves) == 0 {
		return false, nil
	}
	var batch bytes.Buffer
	for _, leaf := range leaves {
		fmt.Fprintf(&batch, "*2\r\n$4\r\nTYPE\r\n$%d\r\n%s\r\n", len(leaf.Key), leaf.Key)
		fmt.Fprintf(&batch, "*2\r\n$3\r\nTTL\r\n$%d\r\n%s\r\n", len(leaf.Key), leaf.Key)
	}
	if _, err := w.Write(batch.Bytes()); err != nil {
		return false, ErrQueryBackendFailure
	}
	receivedAny := false
	for i := range leaves {
		typeLine, err := w.line()
		if err != nil {
			return receivedAny, ErrQueryBackendFailure
		}
		receivedAny = true
		keyType, ok := decodeRedisBrowseTypeReply(typeLine)
		if !ok {
			return true, ErrQueryBackendFailure
		}
		leaves[i].Type = keyType

		ttlLine, err := w.line()
		if err != nil {
			return true, ErrQueryBackendFailure
		}
		ttlPtr, ok := decodeRedisBrowseTTLReply(ttlLine)
		if !ok {
			return true, ErrQueryBackendFailure
		}
		leaves[i].TTLSeconds = ttlPtr
	}
	return true, nil
}

func decodeRedisBrowseTypeReply(line string) (string, bool) {
	if strings.HasPrefix(line, "-NOPERM ") {
		return "unknown", true
	}
	switch line {
	case "+none", "+string", "+list", "+set", "+zset", "+hash", "+stream", "+array", "+gcra":
		return line[1:], true
	}
	if word, ok := strings.CutPrefix(line, "+"); ok && redisSimpleTypeWord.MatchString(word) {
		return "unknown", true
	}
	return "", false
}

func decodeRedisBrowseTTLReply(line string) (*int64, bool) {
	if strings.HasPrefix(line, "-NOPERM ") {
		return nil, true
	}
	text, ok := strings.CutPrefix(line, ":")
	if !ok {
		return nil, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < -2 || strconv.FormatInt(n, 10) != text {
		return nil, false
	}
	v := n
	return &v, true
}

func (w redisWorksheetWire) scanLength(prefix byte) (int, error) {
	line, err := w.line()
	if err != nil || len(line) < 2 || line[0] != prefix {
		return 0, ErrQueryBackendFailure
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 || strconv.Itoa(n) != line[1:] {
		return 0, ErrQueryBackendFailure
	}
	return n, nil
}

func (w redisWorksheetWire) scanBulk(max int) (string, error) {
	n, err := w.scanLength('$')
	if err != nil {
		return "", err
	}
	if n > max {
		return "", ErrQueryResultTooLarge
	}
	var bytes [redisScanKeyMaxBytes + 2]byte
	frame := bytes[:n+2]
	if _, err := io.ReadFull(w.reader, frame); err != nil || frame[n] != '\r' || frame[n+1] != '\n' {
		return "", ErrQueryBackendFailure
	}
	return string(frame[:n]), nil
}
