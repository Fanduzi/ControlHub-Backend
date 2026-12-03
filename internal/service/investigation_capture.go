package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const captureTokenLifetime = 15 * time.Minute

// captureToken binds a save to the evidence the operator actually reviewed, so
// a later re-read cannot silently substitute different samples.
func captureDigest(evidence model.ServiceInvestigation) (string, error) {
	evidence.CaptureToken = ""
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func (s *DeploymentService) signCapture(serviceID uint64, eventID, digest string, now time.Time) (string, error) {
	payload := fmt.Sprintf("v1.%d.%d.%s.%s", now.Unix(), serviceID, eventID, digest)
	mac := hmac.New(sha256.New, s.captureKey)
	if _, err := mac.Write([]byte(payload)); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// verifyCapture rejects an expired, foreign or tampered capture.
func (s *DeploymentService) verifyCapture(token string, serviceID uint64, evidence model.ServiceInvestigation, now time.Time) error {
	invalid := errors.New("the reviewed evidence no longer matches its capture token; reload the investigation")
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return invalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return invalid
	}
	mac, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return invalid
	}
	check := hmac.New(sha256.New, s.captureKey)
	if _, err := check.Write(payload); err != nil {
		return invalid
	}
	if !hmac.Equal(mac, check.Sum(nil)) {
		return invalid
	}
	// A deployment event can contain periods. Compare its signed suffix verbatim.
	fields := strings.SplitN(string(payload), ".", 3)
	if len(fields) != 3 || fields[0] != "v1" {
		return invalid
	}
	issued, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || now.Sub(time.Unix(issued, 0)) > captureTokenLifetime || now.Before(time.Unix(issued, 0).Add(-time.Minute)) {
		return invalid
	}
	if evidence.Selected == nil {
		return invalid
	}
	digest, err := captureDigest(evidence)
	if err != nil || fields[2] != fmt.Sprintf("%d.%s.%s", serviceID, evidence.Selected.EventID, digest) {
		return invalid
	}
	return nil
}
