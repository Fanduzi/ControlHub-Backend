package service

import (
	"context"
	"crypto/tls"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type redisHashPair struct {
	field string
	value string
}

type redisHashScanResult struct {
	pairs     []redisHashPair
	truncated bool
}

type redisSetScanResult struct {
	members   []string
	truncated bool
}

type redisZSetEntry struct {
	member string
	score  string
}

type redisSlowlogEntry struct {
	id           string
	timestampUTC string
	durationUS   string
	commandName  string
}

func readRedisLRANGE(ctx context.Context, address, user, password string, config *tls.Config, key string, start, stop int64, remote *model.QueryExecutionRemoteState) ([]string, error) {
	return readRedisLRANGEPooled(ctx, nil, address, user, password, nil, config, key, start, stop, remote)
}

func readRedisLRANGEPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, start, stop int64, remote *model.QueryExecutionRemoteState) ([]string, error) {
	if start < 0 || stop < start || stop-start >= redisCollectionMaxItems {
		return nil, ErrQueryValidationFailed
	}
	expectedMax := int(stop - start + 1)
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) ([]string, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.send("LRANGE", key, strconv.FormatInt(start, 10), strconv.FormatInt(stop, 10)); err != nil {
			return nil, false, false, err
		}
		n, received, err := wire.readArrayHeader(remote)
		if err != nil {
			return nil, false, received, err
		}
		if n > expectedMax {
			return nil, false, true, ErrQueryBackendFailure
		}
		items := make([]string, 0, n)
		for i := 0; i < n; i++ {
			val, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
			if err != nil {
				return nil, false, true, err
			}
			items = append(items, val)
		}
		*remote = model.QueryExecutionRemoteCompleted
		return items, wire.reader.Buffered() == 0, true, nil
	})
}

func readRedisHGETALL(ctx context.Context, address, user, password string, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisHashScanResult, error) {
	return readRedisHGETALLPooled(ctx, nil, address, user, password, nil, config, key, remote)
}

// readRedisHGETALLPooled implements HGETALL via bounded HSCAN iterations (max 4
// rounds, hard cap 50 pairs, 1 KiB per-cell bound) and never issues raw HGETALL.
func readRedisHGETALLPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisHashScanResult, error) {
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (redisHashScanResult, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		cursor := "0"
		seen := make(map[string]struct{}, redisCollectionMaxItems)
		pairs := make([]redisHashPair, 0, redisCollectionMaxItems)
		truncated := false
		stoppedMidReply := false
		receivedAny := false

		for round := 0; round < redisCollectionScanMaxRounds; round++ {
			if err := wire.send("HSCAN", key, cursor, "COUNT", strconv.Itoa(redisCollectionMaxItems)); err != nil {
				return redisHashScanResult{}, false, receivedAny, err
			}
			outerLen, received, err := wire.readArrayHeader(remote)
			if received {
				receivedAny = true
			}
			if err != nil {
				return redisHashScanResult{}, false, receivedAny, err
			}
			if outerLen != 2 {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			nextCursor, err := wire.readBulkUTF8(20, remote)
			if err != nil {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			cursorVal, err := strconv.ParseUint(nextCursor, 10, 64)
			if err != nil || strconv.FormatUint(cursorVal, 10) != nextCursor {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			n, _, err := wire.readArrayHeader(remote)
			if err != nil {
				return redisHashScanResult{}, false, true, err
			}
			if n%2 != 0 {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			for i := 0; i < n; i += 2 {
				if i >= redisCollectionScanMaxFrames || len(pairs) >= redisCollectionMaxItems {
					truncated = true
					stoppedMidReply = true
					break
				}
				field, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return redisHashScanResult{}, false, true, err
				}
				val, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return redisHashScanResult{}, false, true, err
				}
				if _, dup := seen[field]; !dup {
					seen[field] = struct{}{}
					pairs = append(pairs, redisHashPair{field: field, value: val})
				}
			}
			cursor = nextCursor
			if stoppedMidReply || cursor == "0" {
				break
			}
		}
		truncated = truncated || cursor != "0"
		slices.SortFunc(pairs, func(a, b redisHashPair) int { return strings.Compare(a.field, b.field) })
		*remote = model.QueryExecutionRemoteCompleted
		reusable := !stoppedMidReply && wire.reader.Buffered() == 0
		return redisHashScanResult{pairs: pairs, truncated: truncated}, reusable, true, nil
	})
}

func readRedisSMEMBERS(ctx context.Context, address, user, password string, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisSetScanResult, error) {
	return readRedisSMEMBERSPooled(ctx, nil, address, user, password, nil, config, key, remote)
}

// readRedisSMEMBERSPooled implements SMEMBERS via bounded SSCAN iterations
// (max 4 rounds, hard cap 50 members, 1 KiB bound) and never issues raw SMEMBERS.
func readRedisSMEMBERSPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisSetScanResult, error) {
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (redisSetScanResult, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		cursor := "0"
		seen := make(map[string]struct{}, redisCollectionMaxItems)
		members := make([]string, 0, redisCollectionMaxItems)
		truncated := false
		stoppedMidReply := false
		receivedAny := false

		for round := 0; round < redisCollectionScanMaxRounds; round++ {
			if err := wire.send("SSCAN", key, cursor, "COUNT", strconv.Itoa(redisCollectionMaxItems)); err != nil {
				return redisSetScanResult{}, false, receivedAny, err
			}
			outerLen, received, err := wire.readArrayHeader(remote)
			if received {
				receivedAny = true
			}
			if err != nil {
				return redisSetScanResult{}, false, receivedAny, err
			}
			if outerLen != 2 {
				return redisSetScanResult{}, false, true, ErrQueryBackendFailure
			}
			nextCursor, err := wire.readBulkUTF8(20, remote)
			if err != nil {
				return redisSetScanResult{}, false, true, ErrQueryBackendFailure
			}
			cursorVal, err := strconv.ParseUint(nextCursor, 10, 64)
			if err != nil || strconv.FormatUint(cursorVal, 10) != nextCursor {
				return redisSetScanResult{}, false, true, ErrQueryBackendFailure
			}
			n, _, err := wire.readArrayHeader(remote)
			if err != nil {
				return redisSetScanResult{}, false, true, err
			}
			for i := 0; i < n; i++ {
				if i >= redisCollectionScanMaxFrames || len(members) >= redisCollectionMaxItems {
					truncated = true
					stoppedMidReply = true
					break
				}
				member, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return redisSetScanResult{}, false, true, err
				}
				if _, dup := seen[member]; !dup {
					seen[member] = struct{}{}
					members = append(members, member)
				}
			}
			cursor = nextCursor
			if stoppedMidReply || cursor == "0" {
				break
			}
		}
		truncated = truncated || cursor != "0"
		slices.Sort(members)
		*remote = model.QueryExecutionRemoteCompleted
		reusable := !stoppedMidReply && wire.reader.Buffered() == 0
		return redisSetScanResult{members: members, truncated: truncated}, reusable, true, nil
	})
}

func readRedisZRANGE(ctx context.Context, address, user, password string, config *tls.Config, key string, start, stop int64, withScores bool, remote *model.QueryExecutionRemoteState) ([]redisZSetEntry, error) {
	return readRedisZRANGEPooled(ctx, nil, address, user, password, nil, config, key, start, stop, withScores, remote)
}

func readRedisZRANGEPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, start, stop int64, withScores bool, remote *model.QueryExecutionRemoteState) ([]redisZSetEntry, error) {
	if start < 0 || stop < start || stop-start >= redisCollectionMaxItems {
		return nil, ErrQueryValidationFailed
	}
	expectedMax := int(stop - start + 1)
	if withScores {
		expectedMax *= 2
	}
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) ([]redisZSetEntry, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		args := []string{"ZRANGE", key, strconv.FormatInt(start, 10), strconv.FormatInt(stop, 10)}
		if withScores {
			args = append(args, "WITHSCORES")
		}
		if err := wire.send(args...); err != nil {
			return nil, false, false, err
		}
		n, received, err := wire.readArrayHeader(remote)
		if err != nil {
			return nil, false, received, err
		}
		if n > expectedMax || (withScores && n%2 != 0) {
			return nil, false, true, ErrQueryBackendFailure
		}
		if !withScores {
			entries := make([]redisZSetEntry, 0, n)
			for i := 0; i < n; i++ {
				member, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return nil, false, true, err
				}
				entries = append(entries, redisZSetEntry{member: member})
			}
			*remote = model.QueryExecutionRemoteCompleted
			return entries, wire.reader.Buffered() == 0, true, nil
		}
		entries := make([]redisZSetEntry, 0, n/2)
		for i := 0; i < n; i += 2 {
			member, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
			if err != nil {
				return nil, false, true, err
			}
			score, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
			if err != nil {
				return nil, false, true, err
			}
			entries = append(entries, redisZSetEntry{member: member, score: score})
		}
		*remote = model.QueryExecutionRemoteCompleted
		return entries, wire.reader.Buffered() == 0, true, nil
	})
}

func readRedisSLOWLOG(ctx context.Context, address, user, password string, config *tls.Config, count int, remote *model.QueryExecutionRemoteState) ([]redisSlowlogEntry, error) {
	return readRedisSLOWLOGPooled(ctx, nil, address, user, password, nil, config, count, remote)
}

// readRedisSLOWLOGPooled runs SLOWLOG GET <count> and strips every command
// argument, key, and client identifier on the wire so only id, timestamp_utc,
// duration_us, and the uppercase command name are retained.
func readRedisSLOWLOGPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, count int, remote *model.QueryExecutionRemoteState) ([]redisSlowlogEntry, error) {
	if count < 1 || count > redisSlowlogMaxCount {
		return nil, ErrQueryValidationFailed
	}
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) ([]redisSlowlogEntry, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.send("SLOWLOG", "GET", strconv.Itoa(count)); err != nil {
			return nil, false, false, err
		}
		n, received, err := wire.readArrayHeader(remote)
		if err != nil {
			return nil, false, received, err
		}
		if n > count {
			return nil, false, true, ErrQueryBackendFailure
		}
		entries := make([]redisSlowlogEntry, 0, n)
		for i := 0; i < n; i++ {
			fieldCount, _, err := wire.readArrayHeader(remote)
			if err != nil {
				return nil, false, true, err
			}
			if fieldCount < 4 || fieldCount > 8 {
				return nil, false, true, ErrQueryBackendFailure
			}
			idVal, idText, err := wire.readCanonicalInt64(remote)
			if err != nil || idVal < 0 {
				return nil, false, true, ErrQueryBackendFailure
			}
			tsVal, _, err := wire.readCanonicalInt64(remote)
			if err != nil || tsVal < 0 {
				return nil, false, true, ErrQueryBackendFailure
			}
			durVal, durText, err := wire.readCanonicalInt64(remote)
			if err != nil || durVal < 0 {
				return nil, false, true, ErrQueryBackendFailure
			}
			argc, _, err := wire.readArrayHeader(remote)
			if err != nil || argc < 0 || argc > 64 {
				return nil, false, true, ErrQueryBackendFailure
			}
			cmdName := ""
			for j := 0; j < argc; j++ {
				if j == 0 {
					rawCmd, err := wire.readBulkUTF8(redisSlowlogCommandMaxBytes, remote)
					if err != nil {
						return nil, false, true, ErrQueryBackendFailure
					}
					if tokens := strings.Fields(rawCmd); len(tokens) > 0 {
						cmdName = strings.ToUpper(tokens[0])
					}
				} else {
					if err := wire.skipRESP2Scalar(redisSlowlogSkipMaxBytes); err != nil {
						return nil, false, true, ErrQueryBackendFailure
					}
				}
			}
			for j := 4; j < fieldCount; j++ {
				if err := wire.skipRESP2Scalar(redisSlowlogSkipMaxBytes); err != nil {
					return nil, false, true, ErrQueryBackendFailure
				}
			}
			entries = append(entries, redisSlowlogEntry{
				id:           idText,
				timestampUTC: time.Unix(tsVal, 0).UTC().Format(time.RFC3339),
				durationUS:   durText,
				commandName:  cmdName,
			})
		}
		*remote = model.QueryExecutionRemoteCompleted
		return entries, wire.reader.Buffered() == 0, true, nil
	})
}
