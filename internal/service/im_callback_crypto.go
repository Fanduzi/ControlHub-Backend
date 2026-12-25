package service

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

// IMCallbackHeaders carries the raw provider authentication headers and query
// parameters needed to cryptographically verify an inbound IM callback.
type IMCallbackHeaders struct {
	ContentType           string
	SlackTimestamp        string
	SlackSignature        string
	LarkTimestamp         string
	LarkNonce             string
	LarkSignature         string
	WeComMsgSignature     string
	WeComTimestamp        string
	WeComNonce            string
	WeComHMACTimestamp    string
	WeComHMACNonce        string
	WeComHMACSignature    string
	DingTalkTimestamp     string
	DingTalkSign          string
	DingTalkBodySignature string
}

// ParsedIMCallback holds the verified, normalized action intent extracted from
// an authenticated IM callback payload. Server-owned tier, risk, status, and
// requester fields are NEVER trusted from this struct; they are always reloaded
// fresh from MySQL under FOR UPDATE.
type ParsedIMCallback struct {
	IsChallenge     bool
	Challenge       string
	TenantID        string
	ExternalUserID  string
	EntityType      string
	EntityID        uint64
	ExpectedVersion uint64
	StepOrder       int
	Action          string
	Reason          string
	NonceSeed       string
}

type imActionPayload struct {
	EntityType    string `json:"entityType"`
	EntityID      uint64 `json:"entityId"`
	EntityVersion uint64 `json:"entityVersion,omitempty"`
	Version       uint64 `json:"version,omitempty"`
	StepOrder     int    `json:"stepOrder,omitempty"`
	Action        string `json:"action"`
	Reason        string `json:"reason,omitempty"`
}

// VerifyAndParseIMCallback cryptographically verifies the inbound callback on
// rawBody BEFORE trusting any JSON/form/XML fields, checks the +/-300s replay
// timestamp window, enforces expectedTenantID, and extracts the normalized action.
func VerifyAndParseIMCallback(
	provider string,
	signingSecret string,
	verificationToken string,
	expectedTenantID string,
	headers IMCallbackHeaders,
	rawBody []byte,
	now time.Time,
) (ParsedIMCallback, error) {
	nowUTC := now.UTC()
	switch provider {
	case model.IMProviderSlack:
		return verifyAndParseSlackCallback(signingSecret, expectedTenantID, headers, rawBody, nowUTC)
	case model.IMProviderFeishu:
		return verifyAndParseFeishuCallback(signingSecret, verificationToken, expectedTenantID, headers, rawBody, nowUTC)
	case model.IMProviderWeCom:
		return verifyAndParseWeComCallback(signingSecret, verificationToken, expectedTenantID, headers, rawBody, nowUTC)
	case model.IMProviderDingTalk:
		return verifyAndParseDingTalkCallback(signingSecret, expectedTenantID, headers, rawBody, nowUTC)
	default:
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
}

func verifyUnixSecondsWindow(tsStr string, now time.Time) (int64, bool) {
	tsStr = strings.TrimSpace(tsStr)
	if tsStr == "" {
		return 0, false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return 0, false
	}
	delta := now.Unix() - ts
	if delta < 0 {
		delta = -delta
	}
	return ts, delta <= model.IMCallbackReplayWindowSeconds
}

func verifyUnixMillisWindow(tsStr string, now time.Time) (int64, bool) {
	tsStr = strings.TrimSpace(tsStr)
	if tsStr == "" {
		return 0, false
	}
	tsMs, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return 0, false
	}
	deltaMs := now.UnixMilli() - tsMs
	if deltaMs < 0 {
		deltaMs = -deltaMs
	}
	return tsMs, deltaMs <= model.IMCallbackReplayWindowSeconds*1000
}

func constantTimeStringEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// verifyAndParseSlackCallback verifies Slack's v0=HMAC-SHA256(secret, "v0:"+ts+":"+rawBody)
// over the exact raw request bytes BEFORE extracting payload= form JSON.
func verifyAndParseSlackCallback(signingSecret, expectedTenantID string, headers IMCallbackHeaders, rawBody []byte, now time.Time) (ParsedIMCallback, error) {
	tsStr := strings.TrimSpace(headers.SlackTimestamp)
	sigStr := strings.TrimSpace(headers.SlackSignature)
	if _, ok := verifyUnixSecondsWindow(tsStr, now); !ok || !strings.HasPrefix(sigStr, "v0=") || signingSecret == "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	providedBytes, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(sigStr, "v0=")))
	if err != nil || len(providedBytes) != 32 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte("v0:"))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write(rawBody)
	if subtle.ConstantTimeCompare(providedBytes, mac.Sum(nil)) != 1 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}

	jsonBytes := rawBody
	ct := strings.ToLower(strings.TrimSpace(headers.ContentType))
	if strings.Contains(ct, "application/x-www-form-urlencoded") || bytes.HasPrefix(bytes.TrimSpace(rawBody), []byte("payload=")) {
		vals, parseErr := url.ParseQuery(string(rawBody))
		if parseErr != nil {
			return ParsedIMCallback{}, fmt.Errorf("%w: malformed slack form payload", ErrValidationFailed)
		}
		payloadStr := strings.TrimSpace(vals.Get("payload"))
		if payloadStr == "" {
			return ParsedIMCallback{}, fmt.Errorf("%w: missing slack payload field", ErrValidationFailed)
		}
		jsonBytes = []byte(payloadStr)
	}

	var env struct {
		Type      string `json:"type"`
		TriggerID string `json:"trigger_id"`
		Team      struct {
			ID string `json:"id"`
		} `json:"team"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			ActionTS string `json:"action_ts"`
			Value    string `json:"value"`
		} `json:"actions"`
		Container struct {
			MessageTS string `json:"message_ts"`
		} `json:"container"`
	}
	if err := json.Unmarshal(jsonBytes, &env); err != nil {
		return ParsedIMCallback{}, fmt.Errorf("%w: malformed slack callback json", ErrValidationFailed)
	}
	if !constantTimeStringEqual(strings.TrimSpace(env.Team.ID), expectedTenantID) {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	if len(env.Actions) == 0 {
		return ParsedIMCallback{}, fmt.Errorf("%w: slack callback missing actions", ErrValidationFailed)
	}
	act, err := parseIMActionValue(env.Actions[0].Value)
	if err != nil {
		return ParsedIMCallback{}, err
	}
	expectedVer := act.EntityVersion
	if expectedVer == 0 {
		expectedVer = act.Version
	}
	nonceParts := []string{"slack", tsStr, strings.TrimSpace(env.TriggerID), strings.TrimSpace(env.Actions[0].ActionTS), strings.TrimSpace(env.Container.MessageTS), strings.TrimSpace(env.User.ID), act.EntityType, strconv.FormatUint(act.EntityID, 10), act.Action}
	if expectedVer > 0 {
		nonceParts = append(nonceParts, "v"+strconv.FormatUint(expectedVer, 10))
	}
	if act.StepOrder > 0 {
		nonceParts = append(nonceParts, "s"+strconv.Itoa(act.StepOrder))
	}
	if strings.TrimSpace(env.TriggerID) == "" && strings.TrimSpace(env.Actions[0].ActionTS) == "" {
		sum := sha256.Sum256(rawBody)
		nonceParts = append(nonceParts, hex.EncodeToString(sum[:]))
	}
	return finalizeParsedIMCallback(expectedTenantID, env.User.ID, act, strings.Join(nonceParts, ":"))
}

// verifyAndParseFeishuCallback verifies Feishu/Lark X-Lark-Signature =
// SHA256(timestamp + nonce + encryptKey + rawBody) BEFORE parsing payload JSON.
// Never accepts unsigned verification-token-only requests.
func verifyAndParseFeishuCallback(signingSecret, verificationToken, expectedTenantID string, headers IMCallbackHeaders, rawBody []byte, now time.Time) (ParsedIMCallback, error) {
	tsStr := strings.TrimSpace(headers.LarkTimestamp)
	nonce := strings.TrimSpace(headers.LarkNonce)
	sigStr := strings.TrimSpace(headers.LarkSignature)
	if _, ok := verifyUnixSecondsWindow(tsStr, now); !ok || nonce == "" || sigStr == "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	providedBytes, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(sigStr, "sha256=")))
	if err != nil || len(providedBytes) != 32 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	// Official Feishu signature uses the configured Encrypt Key stored in
	// signingSecret ONLY; NEVER accept plaintext-transmitted verificationToken
	// as a signature key (P0-2).
	if signingSecret == "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	h := sha256.New()
	_, _ = h.Write([]byte(tsStr))
	_, _ = h.Write([]byte(nonce))
	_, _ = h.Write([]byte(signingSecret))
	_, _ = h.Write(rawBody)
	expectedSig := h.Sum(nil)
	if subtle.ConstantTimeCompare(providedBytes, expectedSig) != 1 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}

	var env struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Token     string `json:"token"`
		TenantKey string `json:"tenant_key"`
		OpenID    string `json:"open_id"`
		UserID    string `json:"user_id"`
		Header    struct {
			EventID   string `json:"event_id"`
			TenantKey string `json:"tenant_key"`
			Token     string `json:"token"`
		} `json:"header"`
		Event struct {
			Operator struct {
				OpenID string `json:"open_id"`
				UserID string `json:"user_id"`
			} `json:"operator"`
			Action struct {
				Value json.RawMessage `json:"value"`
			} `json:"action"`
		} `json:"event"`
		Action struct {
			Value json.RawMessage `json:"value"`
		} `json:"action"`
	}
	if err := json.Unmarshal(rawBody, &env); err != nil {
		return ParsedIMCallback{}, fmt.Errorf("%w: malformed feishu callback json", ErrValidationFailed)
	}
	if env.Type == "url_verification" {
		if verificationToken != "" && !constantTimeStringEqual(strings.TrimSpace(env.Token), verificationToken) {
			return ParsedIMCallback{}, ErrIMCallbackUnauthorized
		}
		if strings.TrimSpace(env.Challenge) == "" {
			return ParsedIMCallback{}, fmt.Errorf("%w: missing feishu url_verification challenge", ErrValidationFailed)
		}
		return ParsedIMCallback{
			IsChallenge: true,
			Challenge:   strings.TrimSpace(env.Challenge),
			TenantID:    expectedTenantID,
		}, nil
	}

	if verificationToken != "" {
		providedToken := firstNonEmpty(env.Header.Token, env.Token)
		if !constantTimeStringEqual(providedToken, verificationToken) {
			return ParsedIMCallback{}, ErrIMCallbackUnauthorized
		}
	}

	tenant := strings.TrimSpace(env.Header.TenantKey)
	if tenant == "" {
		tenant = strings.TrimSpace(env.TenantKey)
	}
	if !constantTimeStringEqual(tenant, expectedTenantID) {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}

	extUser := strings.TrimSpace(env.Event.Operator.OpenID)
	if extUser == "" {
		extUser = strings.TrimSpace(env.Event.Operator.UserID)
	}
	if extUser == "" {
		extUser = strings.TrimSpace(env.OpenID)
	}
	if extUser == "" {
		extUser = strings.TrimSpace(env.UserID)
	}

	rawVal := env.Event.Action.Value
	if len(bytes.TrimSpace(rawVal)) == 0 {
		rawVal = env.Action.Value
	}
	act, err := parseIMActionRaw(rawVal)
	if err != nil {
		return ParsedIMCallback{}, err
	}
	eventID := strings.TrimSpace(env.Header.EventID)
	nonceSeed := fmt.Sprintf("feishu:%s:%s:%s", tsStr, nonce, eventID)
	return finalizeParsedIMCallback(expectedTenantID, extUser, act, nonceSeed)
}

// verifyAndParseWeComCallback verifies either:
//  1. Official WeCom encrypted callback envelope (SHA1(sort(token, ts, nonce, encrypt))
//     + AES-256-CBC decrypt via EncodingAESKey in verificationToken + CorpID check), OR
//  2. Signed JSON callback mode (X-WeCom-Timestamp +/-300s + X-WeCom-Nonce +
//     X-WeCom-Signature = HMAC-SHA256(signingSecret, ts+"."+nonce+"."+rawBody)).
func verifyAndParseWeComCallback(signingSecret, verificationToken, expectedTenantID string, headers IMCallbackHeaders, rawBody []byte, now time.Time) (ParsedIMCallback, error) {
	if headers.WeComMsgSignature != "" {
		return verifyWeComEncryptedEnvelope(signingSecret, verificationToken, expectedTenantID, headers, rawBody, now)
	}
	// When EncodingAESKey (verificationToken) is configured, disallow silently
	// downgrading to plaintext HMAC mode when msg_signature is omitted (P2-5).
	if verificationToken != "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	tsStr := strings.TrimSpace(headers.WeComHMACTimestamp)
	nonce := strings.TrimSpace(headers.WeComHMACNonce)
	sigStr := strings.TrimSpace(headers.WeComHMACSignature)
	if _, ok := verifyUnixSecondsWindow(tsStr, now); !ok || nonce == "" || sigStr == "" || signingSecret == "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	providedBytes, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(sigStr, "sha256=")))
	if err != nil || len(providedBytes) != 32 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write([]byte(nonce))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(rawBody)
	if subtle.ConstantTimeCompare(providedBytes, mac.Sum(nil)) != 1 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	return parseWeComDecryptedPayload(expectedTenantID, tsStr, nonce, rawBody)
}

func verifyWeComEncryptedEnvelope(token, encodingAESKey, expectedTenantID string, headers IMCallbackHeaders, rawBody []byte, now time.Time) (ParsedIMCallback, error) {
	tsStr := strings.TrimSpace(headers.WeComTimestamp)
	nonce := strings.TrimSpace(headers.WeComNonce)
	msgSig := strings.TrimSpace(headers.WeComMsgSignature)
	if _, ok := verifyUnixSecondsWindow(tsStr, now); !ok || nonce == "" || msgSig == "" || token == "" || encodingAESKey == "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	var encrypt string
	trimmed := bytes.TrimSpace(rawBody)
	if bytes.HasPrefix(trimmed, []byte("<")) {
		var xmlEnv struct {
			Encrypt string `xml:"Encrypt"`
		}
		if err := xml.Unmarshal(trimmed, &xmlEnv); err != nil || strings.TrimSpace(xmlEnv.Encrypt) == "" {
			return ParsedIMCallback{}, ErrIMCallbackUnauthorized
		}
		encrypt = strings.TrimSpace(xmlEnv.Encrypt)
	} else {
		var jsonEnv struct {
			Encrypt string `json:"encrypt"`
			EncCap  string `json:"Encrypt"`
		}
		if err := json.Unmarshal(trimmed, &jsonEnv); err != nil {
			return ParsedIMCallback{}, ErrIMCallbackUnauthorized
		}
		encrypt = strings.TrimSpace(jsonEnv.Encrypt)
		if encrypt == "" {
			encrypt = strings.TrimSpace(jsonEnv.EncCap)
		}
		if encrypt == "" {
			return ParsedIMCallback{}, ErrIMCallbackUnauthorized
		}
	}

	parts := []string{token, tsStr, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	expectedHex := hex.EncodeToString(sum[:])
	if !constantTimeStringEqual(strings.ToLower(msgSig), expectedHex) {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}

	plaintext, corpID, err := decryptWeComAES(encodingAESKey, encrypt)
	if err != nil || !constantTimeStringEqual(corpID, expectedTenantID) {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	return parseWeComDecryptedPayload(expectedTenantID, tsStr, nonce, plaintext)
}

func decryptWeComAES(encodingAESKey, ciphertextB64 string) ([]byte, string, error) {
	aesKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodingAESKey) + "=")
	if err != nil || len(aesKey) != 32 {
		return nil, "", errors.New("invalid wecom encoding AES key")
	}
	raw, err := base64.StdEncoding.DecodeString(ciphertextB64)
	if err != nil || len(raw) < aes.BlockSize*2 || len(raw)%aes.BlockSize != 0 {
		return nil, "", errors.New("invalid wecom ciphertext")
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, "", err
	}
	out := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(out, raw)
	pad := int(out[len(out)-1])
	if pad < 1 || pad > 32 || pad > len(out) {
		return nil, "", errors.New("invalid wecom PKCS7 padding")
	}
	for i := len(out) - pad; i < len(out); i++ {
		if int(out[i]) != pad {
			return nil, "", errors.New("invalid wecom PKCS7 padding bytes")
		}
	}
	unpadded := out[:len(out)-pad]
	if len(unpadded) < 20 {
		return nil, "", errors.New("wecom decrypted payload too short")
	}
	msgLenU32 := binary.BigEndian.Uint32(unpadded[16:20])
	if msgLenU32 == 0 || uint64(msgLenU32) > uint64(len(unpadded)-20) {
		return nil, "", errors.New("wecom decrypted length out of bounds")
	}
	msgLen := int(msgLenU32)
	msg := unpadded[20 : 20+msgLen]
	corpID := string(unpadded[20+msgLen:])
	return msg, corpID, nil
}

func parseWeComDecryptedPayload(expectedTenantID, tsStr, nonce string, raw []byte) (ParsedIMCallback, error) {
	trimmed := bytes.TrimSpace(raw)
	var (
		corpID   string
		extUser  string
		eventKey string
		taskID   string
		msgID    string
		act      imActionPayload
		err      error
	)
	if bytes.HasPrefix(trimmed, []byte("<")) {
		var xmlBody struct {
			ToUserName   string `xml:"ToUserName"`
			FromUserName string `xml:"FromUserName"`
			EventKey     string `xml:"EventKey"`
			TaskId       string `xml:"TaskId"`
			MsgId        string `xml:"MsgId"`
		}
		if err = xml.Unmarshal(trimmed, &xmlBody); err != nil {
			return ParsedIMCallback{}, fmt.Errorf("%w: malformed wecom xml payload", ErrValidationFailed)
		}
		corpID = strings.TrimSpace(xmlBody.ToUserName)
		extUser = strings.TrimSpace(xmlBody.FromUserName)
		eventKey = strings.TrimSpace(xmlBody.EventKey)
		taskID = strings.TrimSpace(xmlBody.TaskId)
		msgID = strings.TrimSpace(xmlBody.MsgId)
		act, err = parseIMActionValue(eventKey)
		if err != nil {
			return ParsedIMCallback{}, err
		}
	} else {
		var jsonBody struct {
			CorpID       string          `json:"corpId"`
			ToUserName   string          `json:"ToUserName"`
			UserID       string          `json:"userId"`
			FromUserName string          `json:"FromUserName"`
			EventKey     string          `json:"eventKey"`
			TaskID       string          `json:"taskId"`
			MsgID        string          `json:"msgId"`
			Action       json.RawMessage `json:"action"`
		}
		if err = json.Unmarshal(trimmed, &jsonBody); err != nil {
			return ParsedIMCallback{}, fmt.Errorf("%w: malformed wecom json payload", ErrValidationFailed)
		}
		corpID = firstNonEmpty(jsonBody.CorpID, jsonBody.ToUserName)
		extUser = firstNonEmpty(jsonBody.UserID, jsonBody.FromUserName)
		taskID = strings.TrimSpace(jsonBody.TaskID)
		msgID = strings.TrimSpace(jsonBody.MsgID)
		if strings.TrimSpace(jsonBody.EventKey) != "" {
			act, err = parseIMActionValue(jsonBody.EventKey)
		} else {
			act, err = parseIMActionRaw(jsonBody.Action)
		}
		if err != nil {
			return ParsedIMCallback{}, err
		}
	}
	if !constantTimeStringEqual(corpID, expectedTenantID) {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	nonceSeed := fmt.Sprintf("wecom:%s:%s:%s:%s", tsStr, nonce, taskID, msgID)
	return finalizeParsedIMCallback(expectedTenantID, extUser, act, nonceSeed)
}

// verifyAndParseDingTalkCallback verifies DingTalk timestamp (ms, +/-300s),
// sign = Base64(HMAC-SHA256(signingSecret, ts+"\n"+signingSecret)), AND the
// mandatory raw-body integrity header X-ControlHub-Body-Signature =
// "sha256=" + hex(HMAC-SHA256(signingSecret, ts+"."+rawBody)) plus corpId.
// Timestamp-only DingTalk requests without verified raw-body integrity are
// unconditionally rejected for state-changing decisions (ADR-6); operators
// without body-signing middleware continue to review via DingTalk Console URLs.
func verifyAndParseDingTalkCallback(signingSecret, expectedTenantID string, headers IMCallbackHeaders, rawBody []byte, now time.Time) (ParsedIMCallback, error) {
	tsStr := strings.TrimSpace(headers.DingTalkTimestamp)
	signStr := strings.TrimSpace(headers.DingTalkSign)
	bodySig := strings.TrimSpace(headers.DingTalkBodySignature)
	if _, ok := verifyUnixMillisWindow(tsStr, now); !ok || signStr == "" || bodySig == "" || signingSecret == "" {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	providedBytes, err := base64.StdEncoding.DecodeString(signStr)
	if err != nil || len(providedBytes) != 32 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(signingSecret))
	if subtle.ConstantTimeCompare(providedBytes, mac.Sum(nil)) != 1 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	bSig, decErr := hex.DecodeString(strings.ToLower(strings.TrimPrefix(bodySig, "sha256=")))
	if decErr != nil || len(bSig) != 32 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	bmac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = bmac.Write([]byte(tsStr))
	_, _ = bmac.Write([]byte("."))
	_, _ = bmac.Write(rawBody)
	if subtle.ConstantTimeCompare(bSig, bmac.Sum(nil)) != 1 {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}

	var env struct {
		CorpID     string          `json:"corpId"`
		UserID     string          `json:"userId"`
		SenderID   string          `json:"senderStaffId"`
		OutTrackID string          `json:"outTrackId"`
		EventID    string          `json:"eventId"`
		Content    json.RawMessage `json:"content"`
		Value      json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(rawBody, &env); err != nil {
		return ParsedIMCallback{}, fmt.Errorf("%w: malformed dingtalk callback json", ErrValidationFailed)
	}
	if !constantTimeStringEqual(strings.TrimSpace(env.CorpID), expectedTenantID) {
		return ParsedIMCallback{}, ErrIMCallbackUnauthorized
	}
	extUser := firstNonEmpty(env.UserID, env.SenderID)
	rawAction := env.Value
	if len(bytes.TrimSpace(rawAction)) == 0 {
		rawAction = env.Content
	}
	act, err := parseIMActionRaw(rawAction)
	if err != nil {
		return ParsedIMCallback{}, err
	}
	idSeed := firstNonEmpty(env.OutTrackID, env.EventID)
	if idSeed == "" {
		sum := sha256.Sum256(rawBody)
		idSeed = hex.EncodeToString(sum[:])
	}
	nonceSeed := fmt.Sprintf("dingtalk:%s:%s", tsStr, idSeed)
	return finalizeParsedIMCallback(expectedTenantID, extUser, act, nonceSeed)
}

func parseIMActionRaw(raw json.RawMessage) (imActionPayload, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return imActionPayload{}, fmt.Errorf("%w: callback action payload is required", ErrValidationFailed)
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return imActionPayload{}, fmt.Errorf("%w: malformed callback action string", ErrValidationFailed)
		}
		return parseIMActionValue(s)
	}
	var p imActionPayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return imActionPayload{}, fmt.Errorf("%w: malformed callback action object", ErrValidationFailed)
	}
	return p, nil
}

// parseIMActionValue parses either a JSON object string or compact
// "ch:<entityType>:<entityId>:<action>" / "ch:<entityType>:<entityId>:<version>:<action>"
// token emitted on WeCom/DingTalk cards.
func parseIMActionValue(raw string) (imActionPayload, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return imActionPayload{}, fmt.Errorf("%w: callback action value is required", ErrValidationFailed)
	}
	if strings.HasPrefix(s, "{") {
		var p imActionPayload
		if err := json.Unmarshal([]byte(s), &p); err != nil {
			return imActionPayload{}, fmt.Errorf("%w: malformed callback action json", ErrValidationFailed)
		}
		return p, nil
	}
	if strings.HasPrefix(s, "ch:") {
		parts := strings.Split(s, ":")
		switch len(parts) {
		case 4:
			id, err := strconv.ParseUint(parts[2], 10, 64)
			if err != nil || id == 0 {
				return imActionPayload{}, fmt.Errorf("%w: invalid entityId in callback action key", ErrValidationFailed)
			}
			return imActionPayload{
				EntityType: parts[1],
				EntityID:   id,
				Action:     parts[3],
			}, nil
		case 5:
			id, err := strconv.ParseUint(parts[2], 10, 64)
			if err != nil || id == 0 {
				return imActionPayload{}, fmt.Errorf("%w: invalid entityId in callback action key", ErrValidationFailed)
			}
			ver, err := strconv.ParseUint(parts[3], 10, 64)
			if err != nil || ver == 0 {
				return imActionPayload{}, fmt.Errorf("%w: invalid entityVersion in callback action key", ErrValidationFailed)
			}
			return imActionPayload{
				EntityType:    parts[1],
				EntityID:      id,
				EntityVersion: ver,
				Action:        parts[4],
			}, nil
		case 6:
			id, err := strconv.ParseUint(parts[2], 10, 64)
			if err != nil || id == 0 {
				return imActionPayload{}, fmt.Errorf("%w: invalid entityId in callback action key", ErrValidationFailed)
			}
			ver, err := strconv.ParseUint(parts[3], 10, 64)
			if err != nil || ver == 0 {
				return imActionPayload{}, fmt.Errorf("%w: invalid entityVersion in callback action key", ErrValidationFailed)
			}
			stepOrd, err := strconv.Atoi(parts[4])
			if err != nil || stepOrd < 1 || stepOrd > model.MaxApprovalWorkflowStages {
				return imActionPayload{}, fmt.Errorf("%w: invalid stepOrder in callback action key", ErrValidationFailed)
			}
			return imActionPayload{
				EntityType:    parts[1],
				EntityID:      id,
				EntityVersion: ver,
				StepOrder:     stepOrd,
				Action:        parts[5],
			}, nil
		default:
			return imActionPayload{}, fmt.Errorf("%w: malformed callback action key", ErrValidationFailed)
		}
	}
	return imActionPayload{}, fmt.Errorf("%w: unsupported callback action format", ErrValidationFailed)
}

func finalizeParsedIMCallback(tenantID, extUser string, act imActionPayload, nonceSeed string) (ParsedIMCallback, error) {
	extUser = strings.TrimSpace(extUser)
	if _, err := model.ValidateIMExternalUserID(extUser); err != nil {
		return ParsedIMCallback{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	entityType := strings.ToLower(strings.TrimSpace(act.EntityType))
	switch entityType {
	case model.IMCallbackEntityChangeRequest,
		model.IMCallbackEntityRunbookExecution,
		model.IMCallbackEntityQueryAccessRequest,
		model.IMCallbackEntityDataExportTicket:
	default:
		return ParsedIMCallback{}, fmt.Errorf("%w: unsupported entityType %q", ErrValidationFailed, act.EntityType)
	}
	if act.EntityID == 0 {
		return ParsedIMCallback{}, fmt.Errorf("%w: entityId must be positive", ErrValidationFailed)
	}
	action := strings.ToLower(strings.TrimSpace(act.Action))
	switch action {
	case model.IMCallbackActionApprove, model.IMCallbackActionReject:
	case "start", "execute", "dispatch", "freeze_override", "promote", "complete":
		return ParsedIMCallback{}, ErrIMCallbackProductionForbidden
	default:
		return ParsedIMCallback{}, fmt.Errorf("%w: action must be approve or reject", ErrValidationFailed)
	}
	reason := strings.TrimSpace(act.Reason)
	if !utf8.ValidString(reason) || strings.ContainsRune(reason, 0) {
		return ParsedIMCallback{}, fmt.Errorf("%w: reason must be valid UTF-8", ErrValidationFailed)
	}
	if utf8.RuneCountInString(reason) > model.MaxIMRejectionReasonRunes {
		return ParsedIMCallback{}, fmt.Errorf("%w: reason exceeds %d characters", ErrValidationFailed, model.MaxIMRejectionReasonRunes)
	}
	expectedVersion := act.EntityVersion
	if expectedVersion == 0 {
		expectedVersion = act.Version
	}
	if act.StepOrder < 0 || act.StepOrder > model.MaxApprovalWorkflowStages {
		return ParsedIMCallback{}, fmt.Errorf("%w: stepOrder must be between 1 and %d", ErrValidationFailed, model.MaxApprovalWorkflowStages)
	}
	return ParsedIMCallback{
		TenantID:        tenantID,
		ExternalUserID:  extUser,
		EntityType:      entityType,
		EntityID:        act.EntityID,
		ExpectedVersion: expectedVersion,
		StepOrder:       act.StepOrder,
		Action:          action,
		Reason:          reason,
		NonceSeed:       nonceSeed,
	}, nil
}
