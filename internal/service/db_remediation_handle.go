package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

const (
	dbDiagObsHandleAAD     = "db-diag-obs-handle:v1"
	dbDiagObsHandleVersion = 1
	dbDiagObsHandleTTL     = 120 * time.Second
)

// dbRemediationObservationHandle is the stateless multi-replica payload sealed
// inside an opaque observationHandle returned on actionable sessions in
// GET /databases/{id}/diagnostics/overview.
type dbRemediationObservationHandle struct {
	V                int        `json:"v"`
	ActorUserID      uint64     `json:"actorUserId"`
	ResourceID       uint64     `json:"resourceId"`
	TargetGeneration uint64     `json:"targetGeneration"`
	TargetVersion    uint64     `json:"targetVersion"`
	Engine           string     `json:"engine"`
	ServerFlavor     string     `json:"serverFlavor,omitempty"`
	ServerIdentity   string     `json:"serverIdentity,omitempty"`
	SessionID        string     `json:"sessionId"`
	ThreadID         *uint64    `json:"threadId,omitempty"`
	EventID          *uint64    `json:"eventId,omitempty"`
	DBUser           string     `json:"dbUser,omitempty"`
	Instance         string     `json:"instance,omitempty"`
	DatID            *uint32    `json:"datid,omitempty"`
	UseSysID         *uint32    `json:"usesysid,omitempty"`
	BackendType      string     `json:"backendType,omitempty"`
	BackendStart     *time.Time `json:"backendStart,omitempty"`
	XactStart        *time.Time `json:"xactStart,omitempty"`
	QueryStart       *time.Time `json:"queryStart,omitempty"`
	TxnStart         string     `json:"txnStart,omitempty"`
	IssuedAt         time.Time  `json:"issuedAt"`
	ExpiresAt        time.Time  `json:"expiresAt"`
}

func (h dbRemediationObservationHandle) ToFingerprint() model.DBRemediationFingerprint {
	return model.DBRemediationFingerprint{
		SessionID:    h.SessionID,
		ThreadID:     h.ThreadID,
		EventID:      h.EventID,
		DBUser:       h.DBUser,
		Instance:     h.Instance,
		DatID:        h.DatID,
		UseSysID:     h.UseSysID,
		BackendType:  h.BackendType,
		BackendStart: h.BackendStart,
		XactStart:    h.XactStart,
		QueryStart:   h.QueryStart,
		TxnStart:     h.TxnStart,
	}
}

func sealObservationHandle(
	ctx context.Context,
	keyring *credvault.Keyring,
	actorUserID uint64,
	target model.DBDiagTarget,
	serverFlavor string,
	sess model.DBDiagSessionItem,
	now time.Time,
) (string, error) {
	if keyring == nil || actorUserID == 0 || strings.TrimSpace(sess.SessionID) == "" {
		return "", ErrDBRemediationHandleInvalid
	}
	issued := now.UTC().Truncate(time.Microsecond)
	var instStr, backendTypeStr string
	if sess.Instance != nil {
		instStr = strings.TrimSpace(*sess.Instance)
	}
	if sess.BackendType != nil {
		backendTypeStr = strings.TrimSpace(*sess.BackendType)
	}
	payload := dbRemediationObservationHandle{
		V:                dbDiagObsHandleVersion,
		ActorUserID:      actorUserID,
		ResourceID:       target.ResourceID,
		TargetGeneration: target.TargetGeneration,
		TargetVersion:    target.Version,
		Engine:           target.Engine,
		ServerFlavor:     serverFlavor,
		ServerIdentity:   target.BoundHost,
		SessionID:        strings.TrimSpace(sess.SessionID),
		ThreadID:         sess.ThreadID,
		EventID:          sess.EventID,
		DBUser:           sess.DBUser,
		Instance:         instStr,
		DatID:            sess.DatID,
		UseSysID:         sess.UseSysID,
		BackendType:      backendTypeStr,
		BackendStart:     sess.BackendStart,
		XactStart:        sess.XactStart,
		QueryStart:       sess.QueryStart,
		TxnStart:         sess.TxnStart,
		IssuedAt:         issued,
		ExpiresAt:        issued.Add(dbDiagObsHandleTTL),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	// Use local AES-256-GCM sealing (cv1.*) so high-fanout overviews never invoke
	// external KMS GenerateDataKey RPCs per session while remaining seamlessly
	// unsealable across all replicas sharing the local keyset.
	ciphertext, _, err := keyring.EncryptLocal(dbDiagObsHandleAAD, string(raw))
	if err != nil {
		return "", err
	}
	return ciphertext, nil
}

func hashObservationHandle(rawHandle string) string {
	trimmed := strings.TrimSpace(rawHandle)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func unsealAndVerifyObservationHandle(
	ctx context.Context,
	keyring *credvault.Keyring,
	rawHandle string,
	actorUserID uint64,
	target model.DBDiagTarget,
	now time.Time,
) (dbRemediationObservationHandle, string, error) {
	trimmed := strings.TrimSpace(rawHandle)
	if trimmed == "" || len(trimmed) > model.MaxDBRemHandleBytes || keyring == nil {
		return dbRemediationObservationHandle{}, "", ErrDBRemediationHandleInvalid
	}

	plaintext, err := keyring.DecryptContext(ctx, dbDiagObsHandleAAD, trimmed)
	if err != nil {
		return dbRemediationObservationHandle{}, "", ErrDBRemediationHandleInvalid
	}

	var h dbRemediationObservationHandle
	if err := json.Unmarshal([]byte(plaintext), &h); err != nil {
		return dbRemediationObservationHandle{}, "", ErrDBRemediationHandleInvalid
	}
	nowUTC := now.UTC()
	if h.V != dbDiagObsHandleVersion ||
		h.ActorUserID == 0 || h.ActorUserID != actorUserID ||
		h.ResourceID == 0 || h.ResourceID != target.ResourceID ||
		h.TargetGeneration == 0 || h.TargetGeneration != target.TargetGeneration ||
		h.TargetVersion == 0 || h.TargetVersion != target.Version ||
		h.Engine != target.Engine ||
		strings.TrimSpace(h.SessionID) == "" ||
		h.IssuedAt.IsZero() || h.ExpiresAt.IsZero() ||
		h.ExpiresAt.Before(h.IssuedAt) ||
		nowUTC.After(h.ExpiresAt) {
		return dbRemediationObservationHandle{}, "", ErrDBRemediationHandleInvalid
	}

	sum := sha256.Sum256([]byte(trimmed))
	return h, hex.EncodeToString(sum[:]), nil
}
