package service

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func redisApprovalTarget() model.QueryTarget {
	return model.QueryTarget{
		ResourceID: 42,
		ConnectionContext: model.QueryTargetConnectionContext{
			Engine: "redis", Environment: "Staging", Host: "redis.example.test", Port: 6379,
		},
	}
}

func writeRedisApproval(t *testing.T, manifest map[string]any) *RedisWorksheet {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "approval.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return &RedisWorksheet{path: path}
}

func baseRedisManifest() map[string]any {
	return map[string]any{
		"targetId": 42, "environment": "Staging", "address": "redis.example.test:6379",
		"user": "reader", "credentialRef": "REDIS_WORKSHEET_RO", "caPem": "pem", "users": []uint64{7},
		"keys":       map[string]any{"demo:order:note:101": "raw_copy_allowed"},
		"hashFields": map[string]any{"demo:order:101": map[string]any{"status": "raw_copy_allowed"}},
	}
}

// The approval file is the operator's only authorization boundary: key lists,
// field lists and disclosure modes must validate strictly so malformed policy
// fails closed instead of widening reads.
func TestRedisWorksheetApproval(t *testing.T) {
	mutate := func(f func(map[string]any)) map[string]any {
		m := baseRedisManifest()
		f(m)
		return m
	}
	for _, tc := range []struct {
		name     string
		manifest map[string]any
		wantErr  bool
	}{
		{name: "keys and hashFields", manifest: baseRedisManifest()},
		{name: "hashFields only", manifest: mutate(func(m map[string]any) { delete(m, "keys") })},
		{name: "keys only", manifest: mutate(func(m map[string]any) { delete(m, "hashFields") })},
		{name: "metadataKeys only", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["metadataKeys"] = []string{"demo:order:101"}
		})},
		{name: "listKeys only", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["listKeys"] = map[string]any{"demo:order:list:1": "raw_copy_allowed"}
		})},
		{name: "hashKeys only", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["hashKeys"] = map[string]any{"demo:order:hash:1": "masked_no_copy"}
		})},
		{name: "setKeys only", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["setKeys"] = map[string]any{"demo:order:set:1": "raw_copy_allowed"}
		})},
		{name: "zsetKeys only", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["zsetKeys"] = map[string]any{"demo:order:zset:1": "raw_copy_allowed"}
		})},
		{name: "allowSlowlog only", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["allowSlowlog"] = true
		})},
		{name: "allowSlowlog false and no keys fails closed", manifest: mutate(func(m map[string]any) {
			delete(m, "keys")
			delete(m, "hashFields")
			m["allowSlowlog"] = false
		}), wantErr: true},
		{name: "bad list key", manifest: mutate(func(m map[string]any) {
			m["listKeys"] = map[string]any{"demo:order:*": "raw_copy_allowed"}
		}), wantErr: true},
		{name: "bad list mode", manifest: mutate(func(m map[string]any) {
			m["listKeys"] = map[string]any{"demo:order:list:1": "bogus"}
		}), wantErr: true},
		{name: "bad hashKeys mode", manifest: mutate(func(m map[string]any) {
			m["hashKeys"] = map[string]any{"demo:order:hash:1": "bogus"}
		}), wantErr: true},
		{name: "bad setKeys key", manifest: mutate(func(m map[string]any) {
			m["setKeys"] = map[string]any{"demo:order:set 1": "raw_copy_allowed"}
		}), wantErr: true},
		{name: "bad zsetKeys mode", manifest: mutate(func(m map[string]any) {
			m["zsetKeys"] = map[string]any{"demo:order:zset:1": "invalid"}
		}), wantErr: true},
		{name: "bad metadata key", manifest: mutate(func(m map[string]any) {
			m["metadataKeys"] = []string{"demo:order:*"}
		}), wantErr: true},
		{name: "no approvals fails closed", manifest: mutate(func(m map[string]any) { delete(m, "keys"); delete(m, "hashFields") }), wantErr: true},
		{name: "empty inner field map", manifest: mutate(func(m map[string]any) {
			m["hashFields"] = map[string]any{"demo:order:101": map[string]any{}}
		}), wantErr: true},
		{name: "bad hash key", manifest: mutate(func(m map[string]any) {
			m["hashFields"] = map[string]any{"demo:order:101;x": map[string]any{"status": "raw_copy_allowed"}}
		}), wantErr: true},
		{name: "bad field name", manifest: mutate(func(m map[string]any) {
			m["hashFields"] = map[string]any{"demo:order:101": map[string]any{"bad field": "raw_copy_allowed"}}
		}), wantErr: true},
		{name: "overlong field name", manifest: mutate(func(m map[string]any) {
			m["hashFields"] = map[string]any{"demo:order:101": map[string]any{strings.Repeat("f", 129): "raw_copy_allowed"}}
		}), wantErr: true},
		{name: "unknown field mode", manifest: mutate(func(m map[string]any) {
			m["hashFields"] = map[string]any{"demo:order:101": map[string]any{"status": "not_a_mode"}}
		}), wantErr: true},
		{name: "unknown key mode", manifest: mutate(func(m map[string]any) {
			m["keys"] = map[string]any{"demo:order:note:101": "not_a_mode"}
		}), wantErr: true},
		{name: "bad key name", manifest: mutate(func(m map[string]any) {
			m["keys"] = map[string]any{"demo:order:101;x": "raw_copy_allowed"}
		}), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := writeRedisApproval(t, tc.manifest)
			a, err := s.approval(redisApprovalTarget(), 7)
			if tc.wantErr {
				if !errors.Is(err, ErrQueryNotAllowed) {
					t.Fatalf("approval err=%v, want ErrQueryNotAllowed", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("approval err=%v", err)
			}
			if len(a.Keys)+len(a.HashFields)+len(a.MetadataKeys)+len(a.ListKeys)+len(a.HashKeys)+len(a.SetKeys)+len(a.ZSetKeys) == 0 && !a.AllowSlowlog {
				t.Fatal("approval accepted but empty")
			}
		})
	}
}

// Statement parsing is the second boundary: only the exact fixed GET and HGET
// forms may reach Redis; every other shape is a validation refusal before any
// approval or disclosure lookup.
func TestRedisWorksheetStatementShape(t *testing.T) {
	for _, tc := range []struct {
		statement string
		get       bool
		hget      bool
	}{
		{"GET demo:order:101", true, false},
		{"get\tdemo:order:101", true, false},
		{"HGET demo:order:101 status", false, true},
		{"hget demo:order:101 status", false, true},
		{"HGET demo:order:101 field-name_2", false, true},
		{"GET demo:order:101 status", false, false},
		{"HGET demo:order:101", false, false},
		{"HGET demo:order:101 status extra", false, false},
		{"HSET demo:order:101 status x", false, false},
		{"HGETALL demo:order:101", false, false},
		{"HGET demo:order:101 *", false, false},
		{"GET demo:order:101\nGET demo:order:102", false, false},
		{"HGET demo:order:101 status\nHGET demo:order:101 region", false, false},
		{"", false, false},
	} {
		t.Run(strings.ReplaceAll(tc.statement, "\n", "|"), func(t *testing.T) {
			trimmed := strings.Trim(tc.statement, " \t\r\n")
			if got := redisGet.FindStringSubmatch(trimmed) != nil; got != tc.get {
				t.Fatalf("GET match=%v", got)
			}
			if got := redisHGet.FindStringSubmatch(trimmed) != nil; got != tc.hget {
				t.Fatalf("HGET match=%v", got)
			}
		})
	}
}

// Metadata statements get their own fixed grammar: TYPE and TTL accept one
// approved literal key and nothing else — no fields, globs, batches or PTTL.
func TestRedisWorksheetMetadataStatementShape(t *testing.T) {
	for _, tc := range []struct {
		statement string
		match     bool
	}{
		{"TYPE demo:order:101", true},
		{"tYpE\tdemo:order:101", true},
		{"TTL demo:order:101", true},
		{"ttl demo:order:missing", true},
		{"TYPE demo:order:*", false},
		{"TTL demo:order:101 field", false},
		{"TYPE demo:order:101\nTTL demo:order:101", false},
		{"PTTL demo:order:101", false},
		{"EXPIRE demo:order:101 600", false},
	} {
		t.Run(strings.ReplaceAll(tc.statement, "\n", "|"), func(t *testing.T) {
			trimmed := strings.Trim(tc.statement, " \t\r\n")
			if got := redisMetadata.FindStringSubmatch(trimmed) != nil; got != tc.match {
				t.Fatalf("metadata match=%v", got)
			}
		})
	}
}

// The evidence preview is a fixed label so history never carries keys,
// fields or values.
func TestRedisStatementPreview(t *testing.T) {
	for _, tc := range []struct{ statement, want string }{
		{"GET demo:order:101", "Redis GET"},
		{"HGET demo:order:101 status", "Redis HGET"},
		{"  hget\tdemo:order:101\tstatus  ", "Redis HGET"},
		{"TYPE demo:order:101", "Redis TYPE"},
		{"ttl demo:order:missing", "Redis TTL"},
		{"LRANGE demo:order:list 0 9", "Redis LRANGE"},
		{"  lrange\tdemo:order:list\t0\t49  ", "Redis LRANGE"},
		{"HGETALL demo:order:hash", "Redis HGETALL"},
		{"smembers demo:order:set", "Redis SMEMBERS"},
		{"ZRANGE demo:order:zset 0 9 WITHSCORES", "Redis ZRANGE"},
		{"SLOWLOG GET 10", "Redis SLOWLOG"},
		{"slowlog get", "Redis SLOWLOG"},
		{"HSET demo:order:101 status x", "Redis GET"},
		{"", "Redis GET"},
	} {
		if got := redisStatementPreview(tc.statement); got != tc.want {
			t.Fatalf("preview(%q)=%q, want %q", tc.statement, got, tc.want)
		}
	}
}

func TestRedisWorksheetTypedAndSlowlogStatements(t *testing.T) {
	for _, tc := range []struct {
		statement  string
		wantKind   redisCommandKind
		wantStart  int64
		wantStop   int64
		wantScores bool
		wantCount  int
		wantErr    bool
	}{
		{statement: "LRANGE demo:list:1 0 0", wantKind: redisCmdLRange, wantStart: 0, wantStop: 0},
		{statement: "lrange\tdemo:list:1\t0\t49", wantKind: redisCmdLRange, wantStart: 0, wantStop: 49},
		{statement: "LRANGE demo:list:1 10 59", wantKind: redisCmdLRange, wantStart: 10, wantStop: 59},
		{statement: "LRANGE demo:list:1 0 50", wantErr: true},
		{statement: "LRANGE demo:list:1 -1 10", wantErr: true},
		{statement: "LRANGE demo:list:1 0 -1", wantErr: true},
		{statement: "LRANGE demo:list:1 5 4", wantErr: true},
		{statement: "LRANGE demo:list:1 0 1 extra", wantErr: true},
		{statement: "HGETALL demo:hash:1", wantKind: redisCmdHGetAll},
		{statement: "hgetall\tdemo:hash:1", wantKind: redisCmdHGetAll},
		{statement: "HGETALL demo:hash:*", wantErr: true},
		{statement: "HGETALL demo:hash:1 extra", wantErr: true},
		{statement: "SMEMBERS demo:set:1", wantKind: redisCmdSMembers},
		{statement: "smembers demo:set:1", wantKind: redisCmdSMembers},
		{statement: "SMEMBERS demo:set:1 extra", wantErr: true},
		{statement: "ZRANGE demo:zset:1 0 9", wantKind: redisCmdZRange, wantStart: 0, wantStop: 9},
		{statement: "zrange demo:zset:1 5 54 withscores", wantKind: redisCmdZRange, wantStart: 5, wantStop: 54, wantScores: true},
		{statement: "ZRANGE demo:zset:1 0 50 WITHSCORES", wantErr: true},
		{statement: "ZRANGE demo:zset:1 -1 5", wantErr: true},
		{statement: "ZRANGE demo:zset:1 5 2", wantErr: true},
		{statement: "ZRANGE demo:zset:1 0 5 REV", wantErr: true},
		{statement: "SLOWLOG GET", wantKind: redisCmdSlowlog, wantCount: 10},
		{statement: "slowlog\tget\t1", wantKind: redisCmdSlowlog, wantCount: 1},
		{statement: "SLOWLOG GET 25", wantKind: redisCmdSlowlog, wantCount: 25},
		{statement: "SLOWLOG GET 0", wantErr: true},
		{statement: "SLOWLOG GET 26", wantErr: true},
		{statement: "SLOWLOG GET -5", wantErr: true},
		{statement: "SLOWLOG RESET", wantErr: true},
		{statement: "SLOWLOG LEN", wantErr: true},
		{statement: "SLOWLOG GET 5 extra", wantErr: true},
	} {
		t.Run(tc.statement, func(t *testing.T) {
			cmd, err := parseRedisCommand(strings.Trim(tc.statement, " \t\r\n"))
			if tc.wantErr {
				if !errors.Is(err, ErrQueryValidationFailed) {
					t.Fatalf("parseRedisCommand(%q) err=%v, want ErrQueryValidationFailed", tc.statement, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRedisCommand(%q) err=%v", tc.statement, err)
			}
			if cmd.kind != tc.wantKind || cmd.start != tc.wantStart || cmd.stop != tc.wantStop || cmd.withScores != tc.wantScores || cmd.count != tc.wantCount {
				t.Fatalf("parseRedisCommand(%q) = %+v", tc.statement, cmd)
			}
		})
	}
}
