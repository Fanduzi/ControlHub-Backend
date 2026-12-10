package service

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

const (
	redisScanCount       = "64"
	redisScanRounds      = 8
	redisScanMaxKeys     = 50
	redisScanReplyKeys   = 512
	redisScanKeyMaxBytes = 128
	auditRedisKeySearch  = "query.schema.redis_keys.searched"
)

// RedisKeySearchResult exposes only approved key names and whether another
// Redis reply, or more of the current reply, could remain unread.
type RedisKeySearchResult struct {
	Keys      []string `json:"keys"`
	Truncated bool     `json:"truncated"`
}

// SearchKeys is an audited metadata read. Value reads still use the ordinary
// execution path, with independent key and field approval.
func (s *RedisWorksheet) SearchKeys(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, pattern string) (RedisKeySearchResult, error) {
	var empty RedisKeySearchResult
	user, err := personalApprovalUser(identity)
	if err != nil {
		return empty, err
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

func (w redisWorksheetWire) scanKeyNames(prefix string) (RedisKeySearchResult, error) {
	result := RedisKeySearchResult{Keys: []string{}}
	seen := make(map[string]struct{}, redisScanMaxKeys)
	cursor := "0"
	for range redisScanRounds {
		if err := w.expect("*2", "SCAN", cursor, "MATCH", prefix+"*", "COUNT", redisScanCount); err != nil {
			if errors.Is(err, ErrQueryNotAllowed) {
				return RedisKeySearchResult{}, err
			}
			return RedisKeySearchResult{}, ErrQueryBackendFailure
		}
		next, err := w.scanBulk(20)
		if err != nil {
			return RedisKeySearchResult{}, ErrQueryBackendFailure
		}
		value, err := strconv.ParseUint(next, 10, 64)
		if err != nil || strconv.FormatUint(value, 10) != next {
			return RedisKeySearchResult{}, ErrQueryBackendFailure
		}
		cursor = next
		n, err := w.scanLength('*')
		if err != nil {
			return RedisKeySearchResult{}, err
		}
		// COUNT is a hint. Cap actual decoded frames and stop reading before
		// buffering anything outside the key-name or reply budget.
		for i := 0; i < n; i++ {
			if i == redisScanReplyKeys {
				result.Truncated = true
				break
			}
			key, err := w.scanBulk(redisScanKeyMaxBytes)
			if errors.Is(err, ErrQueryResultTooLarge) {
				result.Truncated = true
				break
			}
			if err != nil {
				return RedisKeySearchResult{}, err
			}
			if _, ok := seen[key]; ok || !strings.HasPrefix(key, prefix) || !redisKey.MatchString(key) {
				continue
			}
			if len(result.Keys) == redisScanMaxKeys {
				result.Truncated = true
				break
			}
			seen[key] = struct{}{}
			result.Keys = append(result.Keys, key)
		}
		if result.Truncated || cursor == "0" {
			break
		}
	}
	result.Truncated = result.Truncated || cursor != "0"
	slices.Sort(result.Keys)
	return result, nil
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
