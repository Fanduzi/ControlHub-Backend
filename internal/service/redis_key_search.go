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
	result, err := s.searchKeys(attempt, identity, user, target, pattern)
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
	if err := s.auditKeySearch(evidenceCtx, identity, targetID, outcome); err != nil {
		return empty, ErrQueryBackendFailure
	}
	if err != nil {
		return empty, err
	}
	return result, nil
}

// auditKeySearch keeps the token in the record: a human read writes the user
// column, and a personal token writes the machine column with no user column.
func (s *RedisWorksheet) auditKeySearch(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, outcome string) error {
	if identity.Kind == model.QueryExecutionActorUser {
		return s.execution.executions.InsertAuditEvent(ctx, identity.ID, targetID, auditRedisKeySearch, outcome)
	}
	return s.execution.personalSchema.InsertPersonalMetadataAudit(ctx, identity.ID, targetID, auditRedisKeySearch, outcome)
}

func (s *RedisWorksheet) searchKeys(ctx context.Context, identity model.QueryExecutionIdentity, user uint64, target model.QueryTarget, pattern string) (RedisKeySearchResult, error) {
	var empty RedisKeySearchResult
	if identity.PersonalOwnerID != 0 && !eligiblePersonalTarget(target, false) {
		return empty, ErrQueryNotAllowed
	}
	a, err := s.approval(target, user)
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
	release, ok := s.limiter.acquire(target.ResourceID, identity.ID, a.limits)
	if !ok {
		return empty, ErrQueryRateLimited
	}
	defer release()
	return searchRedisKeyNames(ctx, a.Address, a.User, password, tlsConfig, prefix)
}

func searchRedisKeyNames(ctx context.Context, address, user, password string, config *tls.Config, prefix string) (RedisKeySearchResult, error) {
	wire, cleanup, err := dialRedisWorksheet(ctx, address, user, password, config)
	if err != nil {
		if errors.Is(err, ErrQueryNotAllowed) {
			return RedisKeySearchResult{}, err
		}
		return RedisKeySearchResult{}, ErrQueryBackendFailure
	}
	defer cleanup()
	return wire.scanKeyNames(prefix)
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
