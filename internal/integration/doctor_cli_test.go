//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/opscli"
)

func TestDoctorCLI_RealMySQL(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	jwtSecret := "doctor-it-jwt-secret-must-never-leak-0123456789"
	primaryKeyRaw := bytes.Repeat([]byte{0x21, 0x43}, 16)
	legacyKeyRaw := bytes.Repeat([]byte{0x65, 0x87}, 16)
	primaryKeyB64 := base64.StdEncoding.EncodeToString(primaryKeyRaw)
	legacyKeyB64 := base64.StdEncoding.EncodeToString(legacyKeyRaw)
	bffKeyB64 := base64.StdEncoding.EncodeToString([]byte("abcdef0123456789ABCDEF0123456789"))

	const legacyRef = "DOCTOR_IT_LEGACY_SECRET_RO"
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from query_credential_secrets where credential_ref = ?`, legacyRef)
	})

	// 1. Healthy DB with explicit vault key, explicit replica ID, and valid BFF -> all checks ok.
	healthyEnv := map[string]string{
		"CONTROLHUB_ENVIRONMENT":                       "nonproduction",
		"JWT_SECRET":                                   jwtSecret,
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY":         primaryKeyB64,
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID":      "k2",
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS": "k1=" + legacyKeyB64,
		"CONTROLHUB_REPLICA_ID":                        "doctor-replica-1",
		"CONTROLHUB_BFF_SESSION_KEY":                   bffKeyB64,
		"CONTROLHUB_BFF_CONSOLE_ORIGIN":                "http://localhost:8080",
		"CONTROLHUB_BFF_SECURE_COOKIES":                "false",
	}

	var beforeSecrets, beforeAudits int
	_ = db.QueryRow(`select count(*) from query_credential_secrets`).Scan(&beforeSecrets)
	_ = db.QueryRow(`select count(*) from audit_events`).Scan(&beforeAudits)

	okReport := opscli.RunDoctor(context.Background(), func(k string) string { return healthyEnv[k] }, opscli.DoctorOptions{
		DB:              db,
		EmbeddedConsole: true,
	})
	if okReport.Status != opscli.DoctorOK || okReport.HasFailure() || len(okReport.Checks) != 10 {
		t.Fatalf("healthy doctor report = %+v, want status=ok with 10 checks", okReport)
	}

	// Strictly read-only: no rows added or mutated.
	var afterSecrets, afterAudits int
	_ = db.QueryRow(`select count(*) from query_credential_secrets`).Scan(&afterSecrets)
	_ = db.QueryRow(`select count(*) from audit_events`).Scan(&afterAudits)
	if beforeSecrets != afterSecrets || beforeAudits != afterAudits {
		t.Fatalf("doctor must be strictly read-only: secrets %d->%d audits %d->%d", beforeSecrets, afterSecrets, beforeAudits, afterAudits)
	}

	// 2. Seed one legacy-sealed credential secret -> credential_vault warns hinting `controlhub vault rewrap`.
	legacyKR, err := credvault.NewKeyring("k1", legacyKeyRaw, nil)
	if err != nil {
		t.Fatalf("NewKeyring legacy: %v", err)
	}
	legacyCT, keyID, err := legacyKR.Encrypt(legacyRef, "ro:secret-dsn-password@tcp(127.0.0.1:3306)/orders")
	if err != nil {
		t.Fatalf("Encrypt legacy secret: %v", err)
	}
	now := time.Now().UTC()
	if _, err := db.Exec(`
		insert into query_credential_secrets (credential_ref, key_id, dsn_ciphertext, updated_by_user_id, rotated_at, created_at, updated_at)
		values (?, ?, ?, 1, ?, ?, ?)
	`, legacyRef, keyID, legacyCT, now, now, now); err != nil {
		t.Fatalf("insert legacy secret: %v", err)
	}

	warnReport := opscli.RunDoctor(context.Background(), func(k string) string { return healthyEnv[k] }, opscli.DoctorOptions{
		DB:              db,
		EmbeddedConsole: true,
	})
	if warnReport.Status != opscli.DoctorWarn || warnReport.HasFailure() {
		t.Fatalf("legacy secret doctor report = %+v, want status=warn (exit 0)", warnReport)
	}
	foundVaultWarn := false
	for _, c := range warnReport.Checks {
		if c.Name == "credential_vault" {
			if c.Status != opscli.DoctorWarn || !strings.Contains(c.Message, "controlhub vault rewrap") {
				t.Fatalf("credential_vault check = %+v, want warn with rewrap hint", c)
			}
			foundVaultWarn = true
		}
	}
	if !foundVaultWarn {
		t.Fatal("credential_vault check missing from doctor report")
	}

	// 3. JSON and human output serialize cleanly and leak ZERO secret material.
	var jsonBuf, textBuf bytes.Buffer
	if err := opscli.PrintDoctorReport(&jsonBuf, warnReport, true); err != nil {
		t.Fatalf("PrintDoctorReport JSON: %v", err)
	}
	if err := opscli.PrintDoctorReport(&textBuf, warnReport, false); err != nil {
		t.Fatalf("PrintDoctorReport text: %v", err)
	}
	var decoded opscli.DoctorReport
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil || decoded.Status != opscli.DoctorWarn || len(decoded.Checks) != 10 {
		t.Fatalf("decoded JSON report = (%+v, %v)", decoded, err)
	}
	for _, secret := range []string{jwtSecret, primaryKeyB64, legacyKeyB64, bffKeyB64, "secret-dsn-password", legacyCT} {
		if strings.Contains(jsonBuf.String(), secret) || strings.Contains(textBuf.String(), secret) {
			t.Fatalf("doctor output leaked secret material %q", secret)
		}
	}
}
