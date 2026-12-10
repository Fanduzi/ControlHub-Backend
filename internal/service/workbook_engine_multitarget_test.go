package service

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/gofrs/flock"
)

func mintWorkbookTestCAPEM(t *testing.T) []byte {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func writeJSONFile(t *testing.T, path string, payload any, perm os.FileMode) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

func makeRedisManifest(targetID uint64, env, addr, credRef string, extra func(map[string]any)) map[string]any {
	m := map[string]any{
		"targetId":      targetID,
		"environment":   env,
		"address":       addr,
		"user":          "reader",
		"credentialRef": credRef,
		"caPem":         "pem",
		"users":         []uint64{7},
		"keys":          map[string]any{"demo:key:1": "raw_copy_allowed"},
	}
	if extra != nil {
		extra(m)
	}
	return m
}

func makeRedisTarget(id uint64, env, host string, port int) model.QueryTarget {
	return model.QueryTarget{
		ResourceID: id,
		ConnectionContext: model.QueryTargetConnectionContext{
			Engine: "redis", Environment: env, Host: host, Port: port,
		},
	}
}

func makeMongoManifest(targetID uint64, env, addr, credRef string, allowAggregate bool, extra func(map[string]any)) map[string]any {
	m := map[string]any{
		"targetId":       targetID,
		"environment":    env,
		"address":        addr,
		"user":           "reader",
		"credentialRef":  credRef,
		"caPem":          "pem",
		"users":          []uint64{7},
		"database":       "demo",
		"allowAggregate": allowAggregate,
		"collections": map[string]any{
			"orders": map[string]any{"_id": "raw_copy_allowed", "status": "raw_copy_allowed"},
		},
	}
	if extra != nil {
		extra(m)
	}
	return m
}

func makeMongoTarget(id uint64, env, host string, port int) model.QueryTarget {
	return model.QueryTarget{
		ResourceID: id,
		ConnectionContext: model.QueryTargetConnectionContext{
			Engine: "mongodb", Environment: env, Host: host, Port: port,
		},
	}
}

func makeCHManifest(targetID uint64, env, addr, credRef string, worksheet, dailyCounts, remoteTLS bool, extra func(map[string]any)) map[string]any {
	tbl := map[string]any{
		"UUID":      fmt.Sprintf("cb200000-0000-4000-8000-%012d", targetID),
		"Columns":   []string{"id", "observed_at"},
		"Worksheet": worksheet,
	}
	if dailyCounts {
		tbl["DailyCountColumns"] = []string{"observed_at"}
	}
	m := map[string]any{
		"TargetID":      targetID,
		"Environment":   env,
		"Address":       addr,
		"Database":      "analytics",
		"User":          "preview_reader",
		"CredentialRef": credRef,
		"Users":         []uint64{7},
		"Tables":        map[string]any{"events": tbl},
	}
	if remoteTLS {
		m["remoteTLS"] = true
		m["serverName"] = "ch.staging.internal"
	}
	if extra != nil {
		extra(m)
	}
	return m
}

func writeCHTargetDir(t *testing.T, dir string, manifest map[string]any, caPEM []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lease"), []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	if manifest != nil {
		writeJSONFile(t, filepath.Join(dir, "active.json"), manifest, 0600)
	}
	if caPEM != nil {
		if err := os.WriteFile(filepath.Join(dir, "ca.pem"), caPEM, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkbookEnginesDiagnosticsDisabled(t *testing.T) {
	var nilRedis *RedisWorksheet
	var nilMongo *MongoWorksheet
	var nilCH *CHPreview

	for _, tc := range []struct {
		name string
		got  model.WorkbookEngineDiagnostic
		want model.WorkbookEngineName
	}{
		{"nil redis", nilRedis.Diagnostics(), model.WorkbookEngineRedis},
		{"empty redis", (&RedisWorksheet{}).Diagnostics(), model.WorkbookEngineRedis},
		{"nil mongo", nilMongo.Diagnostics(), model.WorkbookEngineMongoDB},
		{"empty mongo", (&MongoWorksheet{}).Diagnostics(), model.WorkbookEngineMongoDB},
		{"nil ch", nilCH.Diagnostics(), model.WorkbookEngineClickHouse},
		{"empty ch", (&CHPreview{}).Diagnostics(), model.WorkbookEngineClickHouse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got.Engine != tc.want || tc.got.Mode != model.WorkbookEngineModeDisabled || tc.got.InvalidFileCount != 0 || len(tc.got.ConfiguredTargets) != 0 || tc.got.ConfiguredTargets == nil {
				t.Fatalf("unexpected disabled diagnostic: %+v", tc.got)
			}
		})
	}
}

func TestRedisWorksheetSingleAndMultiTarget(t *testing.T) {
	t.Run("single file mode backward compatibility and diagnostics", func(t *testing.T) {
		dir := t.TempDir()
		filePath := filepath.Join(dir, "active.json")
		writeJSONFile(t, filePath, makeRedisManifest(101, "Staging", "127.0.0.1:6379", "REDIS_A_RO", func(m map[string]any) {
			m["hashFields"] = map[string]any{"demo:h:1": map[string]any{"f": "raw_copy_allowed"}}
			m["metadataKeys"] = []string{"demo:key:1"}
			m["searchPrefixes"] = []string{"demo:"}
			m["allowSlowlog"] = true
		}), 0600)

		ws := &RedisWorksheet{path: filePath}
		diag := ws.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeSingle || diag.InvalidFileCount != 0 || len(diag.ConfiguredTargets) != 1 {
			t.Fatalf("unexpected single diag: %+v", diag)
		}
		got := diag.ConfiguredTargets[0]
		wantCaps := []string{"get", "hget", "key_search", "metadata", "slowlog"}
		if got.TargetID != 101 || got.Environment != "Staging" || got.CredentialRef != "REDIS_A_RO" || !slices.Equal(got.Capabilities, wantCaps) {
			t.Fatalf("unexpected target summary: %+v", got)
		}
		if _, err := ws.approval(makeRedisTarget(101, "Staging", "127.0.0.1", 6379), 7); err != nil {
			t.Fatalf("single approval failed: %v", err)
		}
		if _, err := ws.approval(makeRedisTarget(102, "Staging", "127.0.0.1", 6379), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("unexpected non-matching target approval: %v", err)
		}
	})

	t.Run("multi target directory with valid, invalid, symlink, bad perms, and skipped non-json", func(t *testing.T) {
		dir := t.TempDir()
		writeJSONFile(t, filepath.Join(dir, "b-target.json"), makeRedisManifest(202, "Development", "127.0.0.1:6380", "REDIS_B_RO", func(m map[string]any) {
			m["listKeys"] = map[string]any{"demo:list:1": "raw_copy_allowed"}
		}), 0600)
		writeJSONFile(t, filepath.Join(dir, "a-target.json"), makeRedisManifest(201, "Staging", "127.0.0.1:6379", "REDIS_A_RO", func(m map[string]any) {
			m["allowSlowlog"] = true
		}), 0600)

		// Ignored non-.json entries (must not increment invalidFileCount).
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("docs"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a-target.json.next"), []byte("atomic-tmp"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "nested-subdir"), 0700); err != nil {
			t.Fatal(err)
		}

		// Invalid .json entries (5 total): corrupt JSON, bad permissions, symlink, subdir named .json, invalid approval.
		if err := os.WriteFile(filepath.Join(dir, "bad1-corrupt.json"), []byte("{not-json"), 0600); err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(dir, "bad2-perms.json"), makeRedisManifest(299, "Staging", "127.0.0.1:6399", "REDIS_BAD_RO", nil), 0664)
		if err := os.Symlink(filepath.Join(dir, "a-target.json"), filepath.Join(dir, "bad3-link.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "bad4-dir.json"), 0700); err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(dir, "bad5-prod.json"), makeRedisManifest(298, "Production", "127.0.0.1:6398", "REDIS_PROD_RO", nil), 0600)

		ws := &RedisWorksheet{path: dir}
		diag := ws.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeMulti || diag.InvalidFileCount != 5 || len(diag.ConfiguredTargets) != 2 {
			t.Fatalf("unexpected multi diag: %+v", diag)
		}
		if diag.ConfiguredTargets[0].TargetID != 201 || diag.ConfiguredTargets[1].TargetID != 202 {
			t.Fatalf("targets not sorted by targetId: %+v", diag.ConfiguredTargets)
		}
		if _, err := ws.approval(makeRedisTarget(201, "Staging", "127.0.0.1", 6379), 7); err != nil {
			t.Fatalf("target 201 failed: %v", err)
		}
		if _, err := ws.approval(makeRedisTarget(202, "Development", "127.0.0.1", 6380), 7); err != nil {
			t.Fatalf("target 202 failed: %v", err)
		}
		if _, err := ws.approval(makeRedisTarget(299, "Staging", "127.0.0.1", 6399), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("insecure perms target admitted: %v", err)
		}
	})

	t.Run("duplicate targetId rejects both conflicting files while preserving other targets", func(t *testing.T) {
		dir := t.TempDir()
		writeJSONFile(t, filepath.Join(dir, "dup-a.json"), makeRedisManifest(301, "Staging", "127.0.0.1:6379", "REDIS_DUP_A", nil), 0600)
		writeJSONFile(t, filepath.Join(dir, "dup-b.json"), makeRedisManifest(301, "Staging", "127.0.0.1:6379", "REDIS_DUP_B", nil), 0600)
		writeJSONFile(t, filepath.Join(dir, "valid.json"), makeRedisManifest(302, "Staging", "127.0.0.1:6380", "REDIS_OK", nil), 0600)

		ws := &RedisWorksheet{path: dir}
		diag := ws.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeMulti || diag.InvalidFileCount != 2 || len(diag.ConfiguredTargets) != 1 || diag.ConfiguredTargets[0].TargetID != 302 {
			t.Fatalf("unexpected duplicate diag: %+v", diag)
		}
		if _, err := ws.approval(makeRedisTarget(301, "Staging", "127.0.0.1", 6379), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("duplicate targetId 301 was admitted: %v", err)
		}
		if _, err := ws.approval(makeRedisTarget(302, "Staging", "127.0.0.1", 6380), 7); err != nil {
			t.Fatalf("valid sibling target 302 failed: %v", err)
		}
	})

	t.Run("root symlink and insecure root permissions fail closed", func(t *testing.T) {
		realDir := t.TempDir()
		writeJSONFile(t, filepath.Join(realDir, "a.json"), makeRedisManifest(401, "Staging", "127.0.0.1:6379", "REDIS_A", nil), 0600)

		linkParent := t.TempDir()
		linkPath := filepath.Join(linkParent, "redis-link")
		if err := os.Symlink(realDir, linkPath); err != nil {
			t.Fatal(err)
		}
		linkWS := &RedisWorksheet{path: linkPath}
		if diag := linkWS.Diagnostics(); len(diag.ConfiguredTargets) != 0 || diag.InvalidFileCount != 1 {
			t.Fatalf("symlink root was not rejected: %+v", diag)
		}
		if _, err := linkWS.approval(makeRedisTarget(401, "Staging", "127.0.0.1", 6379), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("symlink root admitted approval: %v", err)
		}

		if err := os.Chmod(realDir, 0775); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(realDir, 0700)
		permWS := &RedisWorksheet{path: realDir}
		if diag := permWS.Diagnostics(); diag.Mode != model.WorkbookEngineModeMulti || len(diag.ConfiguredTargets) != 0 || diag.InvalidFileCount != 1 {
			t.Fatalf("group-writable root dir was not rejected: %+v", diag)
		}
		if _, err := permWS.approval(makeRedisTarget(401, "Staging", "127.0.0.1", 6379), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("group-writable root admitted approval: %v", err)
		}
	})

	t.Run("cap at 32 targets counts excess in invalidFileCount", func(t *testing.T) {
		dir := t.TempDir()
		for i := 1; i <= 35; i++ {
			id := uint64(1000 + i)
			writeJSONFile(t, filepath.Join(dir, fmt.Sprintf("target-%02d.json", i)),
				makeRedisManifest(id, "Staging", fmt.Sprintf("127.0.0.1:%d", 16000+i), fmt.Sprintf("REDIS_%02d", i), nil), 0600)
		}
		ws := &RedisWorksheet{path: dir}
		diag := ws.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeMulti || len(diag.ConfiguredTargets) != model.WorkbookEngineMaxTargets || diag.InvalidFileCount != 3 {
			t.Fatalf("unexpected cap diag: len=%d invalid=%d", len(diag.ConfiguredTargets), diag.InvalidFileCount)
		}
		if _, err := ws.approval(makeRedisTarget(1032, "Staging", "127.0.0.1", 16032), 7); err != nil {
			t.Fatalf("32nd target should be admitted: %v", err)
		}
		if _, err := ws.approval(makeRedisTarget(1033, "Staging", "127.0.0.1", 16033), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("33rd target should be rejected: %v", err)
		}
	})

	t.Run("per-target rate limiter isolation", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		ws := &RedisWorksheet{limiter: newWorksheetRunLimiter(func() time.Time { return now })}
		strict := worksheetRunLimits{maxConcurrentRuns: 1, maxConcurrentRunsPerUser: 1, runsPerSecond: 1, runsPerMinutePerUser: 1}

		relA, ok := ws.limiter.acquire(101, 7, strict)
		if !ok {
			t.Fatal("target 101 initial acquire failed")
		}
		if _, ok := ws.limiter.acquire(101, 7, strict); ok {
			t.Fatal("target 101 should be throttled on concurrent/second acquire")
		}
		// Throttling target 101 must NOT affect target 102 for the same user.
		relB, ok := ws.limiter.acquire(102, 7, strict)
		if !ok {
			t.Fatal("target 102 should remain unaffected while target 101 is throttled")
		}
		relA()
		relB()
		// Even after release, target 101's 1/min bucket is spent, while target 103 has full budget.
		if _, ok := ws.limiter.acquire(101, 7, strict); ok {
			t.Fatal("target 101 token bucket should remain exhausted")
		}
		if relC, ok := ws.limiter.acquire(103, 7, strict); !ok {
			t.Fatal("target 103 should acquire cleanly")
		} else {
			relC()
		}
	})
}

func TestMongoWorksheetSingleAndMultiTarget(t *testing.T) {
	t.Run("single file mode", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "mongo.json")
		writeJSONFile(t, filePath, makeMongoManifest(501, "Staging", "127.0.0.1:27017", "MONGO_A_RO", true, nil), 0600)
		ws := &MongoWorksheet{path: filePath}
		diag := ws.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeSingle || diag.InvalidFileCount != 0 || len(diag.ConfiguredTargets) != 1 {
			t.Fatalf("unexpected single diag: %+v", diag)
		}
		if !slices.Equal(diag.ConfiguredTargets[0].Capabilities, []string{"aggregate", "find"}) {
			t.Fatalf("unexpected mongo capabilities: %v", diag.ConfiguredTargets[0].Capabilities)
		}
		if _, err := ws.approval(makeMongoTarget(501, "Staging", "127.0.0.1", 27017), 7); err != nil {
			t.Fatalf("single mongo approval failed: %v", err)
		}
	})

	t.Run("multi target directory with duplicates, invalid files, cap, and limiter isolation", func(t *testing.T) {
		dir := t.TempDir()
		writeJSONFile(t, filepath.Join(dir, "t1.json"), makeMongoManifest(601, "Staging", "127.0.0.1:27017", "MONGO_1", false, nil), 0600)
		writeJSONFile(t, filepath.Join(dir, "t2.json"), makeMongoManifest(602, "Test", "127.0.0.1:27018", "MONGO_2", true, nil), 0600)
		writeJSONFile(t, filepath.Join(dir, "dup1.json"), makeMongoManifest(603, "Staging", "127.0.0.1:27019", "MONGO_D1", false, nil), 0600)
		writeJSONFile(t, filepath.Join(dir, "dup2.json"), makeMongoManifest(603, "Staging", "127.0.0.1:27019", "MONGO_D2", false, nil), 0600)
		if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dir, "t1.json"), filepath.Join(dir, "sym.json")); err != nil {
			t.Fatal(err)
		}

		ws := &MongoWorksheet{path: dir, limiter: newWorksheetRunLimiter(time.Now)}
		diag := ws.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeMulti || diag.InvalidFileCount != 4 || len(diag.ConfiguredTargets) != 2 {
			t.Fatalf("unexpected mongo multi diag: %+v", diag)
		}
		if diag.ConfiguredTargets[0].TargetID != 601 || !slices.Equal(diag.ConfiguredTargets[0].Capabilities, []string{"find"}) {
			t.Fatalf("target 601 mismatch: %+v", diag.ConfiguredTargets[0])
		}
		if diag.ConfiguredTargets[1].TargetID != 602 || !slices.Equal(diag.ConfiguredTargets[1].Capabilities, []string{"aggregate", "find"}) {
			t.Fatalf("target 602 mismatch: %+v", diag.ConfiguredTargets[1])
		}
		if _, err := ws.approval(makeMongoTarget(601, "Staging", "127.0.0.1", 27017), 7); err != nil {
			t.Fatalf("target 601 approval failed: %v", err)
		}
		if _, err := ws.approval(makeMongoTarget(602, "Test", "127.0.0.1", 27018), 7); err != nil {
			t.Fatalf("target 602 approval failed: %v", err)
		}
		if _, err := ws.approval(makeMongoTarget(603, "Staging", "127.0.0.1", 27019), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("duplicate target 603 admitted: %v", err)
		}

		strict := worksheetRunLimits{maxConcurrentRuns: 1, maxConcurrentRunsPerUser: 1, runsPerSecond: 1, runsPerMinutePerUser: 1}
		rel1, ok := ws.limiter.acquire(601, 7, strict)
		if !ok {
			t.Fatal("601 acquire failed")
		}
		defer rel1()
		if _, ok := ws.limiter.acquire(601, 7, strict); ok {
			t.Fatal("601 should throttle")
		}
		rel2, ok := ws.limiter.acquire(602, 7, strict)
		if !ok {
			t.Fatal("602 must not be affected by 601 throttle")
		}
		rel2()

		// 32-target cap test.
		capDir := t.TempDir()
		for i := 1; i <= 34; i++ {
			id := uint64(2000 + i)
			writeJSONFile(t, filepath.Join(capDir, fmt.Sprintf("m-%02d.json", i)),
				makeMongoManifest(id, "Staging", fmt.Sprintf("127.0.0.1:%d", 27000+i), fmt.Sprintf("MONGO_%02d", i), false, nil), 0600)
		}
		capWS := &MongoWorksheet{path: capDir}
		capDiag := capWS.Diagnostics()
		if len(capDiag.ConfiguredTargets) != model.WorkbookEngineMaxTargets || capDiag.InvalidFileCount != 2 {
			t.Fatalf("unexpected mongo cap diag: len=%d invalid=%d", len(capDiag.ConfiguredTargets), capDiag.InvalidFileCount)
		}
		if _, err := capWS.approval(makeMongoTarget(2033, "Staging", "127.0.0.1", 27033), 7); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("33rd mongo target should fail closed: %v", err)
		}
	})
}

func TestCHPreviewSingleAndMultiTarget(t *testing.T) {
	caA := mintWorkbookTestCAPEM(t)
	caB := mintWorkbookTestCAPEM(t)

	t.Run("single target directory backward compatibility and maintenance lock", func(t *testing.T) {
		dir := t.TempDir()
		writeCHTargetDir(t, dir, makeCHManifest(701, "Staging", "127.0.0.1:9440", "CH_SINGLE_RO", true, true, false, nil), caA)

		ch := &CHPreview{dir: dir}
		defer ch.Close()

		diag := ch.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeSingle || diag.InvalidFileCount != 0 || len(diag.ConfiguredTargets) != 1 {
			t.Fatalf("unexpected single ch diag: %+v", diag)
		}
		wantCaps := []string{"daily_counts", "preview", "worksheet"}
		if diag.ConfiguredTargets[0].TargetID != 701 || !slices.Equal(diag.ConfiguredTargets[0].Capabilities, wantCaps) {
			t.Fatalf("unexpected single ch target summary: %+v", diag.ConfiguredTargets[0])
		}
		lease, err := ch.acquireTarget(701)
		if err != nil {
			t.Fatalf("acquireTarget(701) failed: %v", err)
		}
		lease.Close()

		// Exclusive maintenance lock blocks acquisition without flagging corrupt config.
		maint := flock.New(filepath.Join(dir, "lease"))
		if err := maint.Lock(); err != nil {
			t.Fatal(err)
		}
		if _, err := ch.acquireTarget(701); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("expected ErrQueryNotAllowed during maintenance lock, got %v", err)
		}
		maintDiag := ch.Diagnostics()
		if maintDiag.Mode != model.WorkbookEngineModeSingle || len(maintDiag.ConfiguredTargets) != 0 || maintDiag.InvalidFileCount != 0 {
			t.Fatalf("unexpected diag during maintenance: %+v", maintDiag)
		}
		_ = maint.Unlock()
	})

	t.Run("multi target directory with isolation, invalid subdirs, duplicates, cap, limiter, and Close()", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0700); err != nil {
			t.Fatal(err)
		}
		subA := filepath.Join(root, "target-a")
		subB := filepath.Join(root, "target-b")
		writeCHTargetDir(t, subA, makeCHManifest(801, "Staging", "127.0.0.1:9440", "CH_A_RO", false, false, false, func(m map[string]any) {
			m["limits"] = map[string]any{"maxConcurrentRuns": 1, "maxConcurrentRunsPerUser": 1, "runsPerSecond": 1, "runsPerMinutePerUser": 1}
		}), caA)
		writeCHTargetDir(t, subB, makeCHManifest(802, "Development", "ch.staging.internal:9440", "CH_B_RO", true, true, true, func(m map[string]any) {
			m["limits"] = map[string]any{"maxConcurrentRuns": 1, "maxConcurrentRunsPerUser": 1, "runsPerSecond": 1, "runsPerMinutePerUser": 1}
		}), caB)

		// Ignored non-symlink regular file in root.
		if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("ignore me"), 0600); err != nil {
			t.Fatal(err)
		}

		// Invalid subdirectories (5 total):
		// 1. missing active.json
		writeCHTargetDir(t, filepath.Join(root, "bad1-no-active"), nil, caA)
		// 2. invalid ca.pem
		writeCHTargetDir(t, filepath.Join(root, "bad2-bad-ca"), makeCHManifest(890, "Staging", "127.0.0.1:9441", "CH_BAD_CA", false, false, false, nil), []byte("not-a-cert"))
		// 3. insecure subdir permissions
		badPermDir := filepath.Join(root, "bad3-perms")
		writeCHTargetDir(t, badPermDir, makeCHManifest(891, "Staging", "127.0.0.1:9442", "CH_BAD_PERM", false, false, false, nil), caA)
		if err := os.Chmod(badPermDir, 0775); err != nil {
			t.Fatal(err)
		}
		// 4. symlink subdir
		if err := os.Symlink(subA, filepath.Join(root, "bad4-symlink")); err != nil {
			t.Fatal(err)
		}
		// 5-6. duplicate targetId across two subdirs (both rejected -> +2)
		writeCHTargetDir(t, filepath.Join(root, "dup-1"), makeCHManifest(899, "Staging", "127.0.0.1:9443", "CH_DUP_1", false, false, false, nil), caA)
		writeCHTargetDir(t, filepath.Join(root, "dup-2"), makeCHManifest(899, "Staging", "127.0.0.1:9444", "CH_DUP_2", false, false, false, nil), caB)

		ch := &CHPreview{dir: root}
		diag := ch.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeMulti || diag.InvalidFileCount != 6 || len(diag.ConfiguredTargets) != 2 {
			t.Fatalf("unexpected multi ch diag: %+v", diag)
		}
		if diag.ConfiguredTargets[0].TargetID != 801 || !slices.Equal(diag.ConfiguredTargets[0].Capabilities, []string{"preview"}) {
			t.Fatalf("target 801 mismatch: %+v", diag.ConfiguredTargets[0])
		}
		if diag.ConfiguredTargets[1].TargetID != 802 || !slices.Equal(diag.ConfiguredTargets[1].Capabilities, []string{"daily_counts", "preview", "remote_tls", "worksheet"}) {
			t.Fatalf("target 802 mismatch: %+v", diag.ConfiguredTargets[1])
		}

		// Duplicate target 899 fails closed.
		if _, err := ch.acquireTarget(899); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("duplicate ch target 899 admitted: %v", err)
		}

		// Maintenance exclusive lock on target-a does NOT block target-b!
		maintA := flock.New(filepath.Join(subA, "lease"))
		if err := maintA.Lock(); err != nil {
			t.Fatal(err)
		}
		if _, err := ch.acquireTarget(801); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("target 801 should be blocked under maintenance lock: %v", err)
		}
		leaseB, err := ch.acquireTarget(802)
		if err != nil {
			t.Fatalf("target 802 must stay available while target 801 is in maintenance: %v", err)
		}
		if string(leaseB.ca) != string(caB) {
			t.Fatal("target 802 did not load its own CA bundle")
		}
		leaseB.Close()
		_ = maintA.Unlock()

		// Acquire both targets simultaneously and verify per-target limiter isolation + Close() releases ALL lease locks.
		leaseA, err := ch.acquireTarget(801)
		if err != nil {
			t.Fatalf("acquireTarget(801) failed: %v", err)
		}
		leaseB, err = ch.acquireTarget(802)
		if err != nil {
			t.Fatalf("acquireTarget(802) failed: %v", err)
		}

		// Per-target rate-limiter isolation.
		relLimA, ok := ch.acquireRunLimit(801, 7, leaseA.approval)
		if !ok {
			t.Fatal("801 limiter acquire failed")
		}
		if _, ok := ch.acquireRunLimit(801, 7, leaseA.approval); ok {
			t.Fatal("801 should throttle second concurrent run")
		}
		relLimB, ok := ch.acquireRunLimit(802, 7, leaseB.approval)
		if !ok {
			t.Fatal("802 limiter must not be affected by 801 throttle")
		}
		relLimA()
		relLimB()

		// While leaseA and leaseB are held, exclusive locks on both lease files must NOT succeed.
		probeA := flock.New(filepath.Join(subA, "lease"))
		probeB := flock.New(filepath.Join(subB, "lease"))
		if locked, err := probeA.TryLock(); err != nil || locked {
			t.Fatalf("target-a lease was not held: locked=%v err=%v", locked, err)
		}
		if locked, err := probeB.TryLock(); err != nil || locked {
			t.Fatalf("target-b lease was not held: locked=%v err=%v", locked, err)
		}

		// Close() must release ALL held lease locks cleanly across all subdirectories.
		if err := ch.Close(); err != nil {
			t.Fatalf("CHPreview.Close() err: %v", err)
		}
		if locked, err := probeA.TryLock(); err != nil || !locked {
			t.Fatalf("target-a lease not released by Close(): locked=%v err=%v", locked, err)
		}
		_ = probeA.Unlock()
		if locked, err := probeB.TryLock(); err != nil || !locked {
			t.Fatalf("target-b lease not released by Close(): locked=%v err=%v", locked, err)
		}
		_ = probeB.Unlock()

		// Post-Close acquisitions fail closed.
		if _, err := ch.acquireTarget(801); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("expected ErrQueryNotAllowed after Close(), got %v", err)
		}
	})

	t.Run("cap at 32 subdirectories and root security checks", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0700); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 35; i++ {
			id := uint64(3000 + i)
			sub := filepath.Join(root, fmt.Sprintf("ch-%02d", i))
			writeCHTargetDir(t, sub, makeCHManifest(id, "Staging", fmt.Sprintf("127.0.0.1:%d", 19000+i), fmt.Sprintf("CH_%02d", i), false, false, false, nil), caA)
		}
		ch := &CHPreview{dir: root}
		defer ch.Close()

		diag := ch.Diagnostics()
		if diag.Mode != model.WorkbookEngineModeMulti || len(diag.ConfiguredTargets) != model.WorkbookEngineMaxTargets || diag.InvalidFileCount != 3 {
			t.Fatalf("unexpected ch cap diag: len=%d invalid=%d", len(diag.ConfiguredTargets), diag.InvalidFileCount)
		}
		if lease, err := ch.acquireTarget(3032); err != nil {
			t.Fatalf("32nd ch target failed: %v", err)
		} else {
			lease.Close()
		}
		if _, err := ch.acquireTarget(3033); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("33rd ch target should fail closed: %v", err)
		}

		// Symlink root fails closed.
		linkPath := filepath.Join(t.TempDir(), "ch-root-link")
		if err := os.Symlink(root, linkPath); err != nil {
			t.Fatal(err)
		}
		linkCH := &CHPreview{dir: linkPath}
		if d := linkCH.Diagnostics(); len(d.ConfiguredTargets) != 0 || d.InvalidFileCount != 1 {
			t.Fatalf("symlink root was not rejected: %+v", d)
		}

		// Group-writable root fails closed.
		if err := os.Chmod(root, 0775); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(root, 0700)
		if d := ch.Diagnostics(); len(d.ConfiguredTargets) != 0 || d.InvalidFileCount != 1 {
			t.Fatalf("group-writable root was not rejected: %+v", d)
		}
	})
}
