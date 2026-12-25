package service

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func signSlackForTest(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("v0:" + ts + ":" + string(body)))
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func signFeishuForTest(key, ts, nonce string, body []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(ts + nonce + key + string(body)))
	return hex.EncodeToString(h.Sum(nil))
}

func signDingTalkForTest(secret, tsMs string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(tsMs + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func signDingTalkBodyForTest(secret, tsMs string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(tsMs))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func encryptWeComForTest(t *testing.T, aesKeyBytes []byte, plaintext []byte, corpID string) (encodingAESKey, encryptB64 string) {
	t.Helper()
	encodingAESKey = strings.TrimRight(base64.StdEncoding.EncodeToString(aesKeyBytes), "=")
	var buf bytes.Buffer
	buf.Write(bytes.Repeat([]byte{0x42}, 16))
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plaintext)))
	buf.Write(lenBuf[:])
	buf.Write(plaintext)
	buf.WriteString(corpID)
	padLen := 32 - (buf.Len() % 32)
	if padLen == 0 {
		padLen = 32
	}
	buf.Write(bytes.Repeat([]byte{byte(padLen)}, padLen))

	block, err := aes.NewCipher(aesKeyBytes)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	ct := make([]byte, buf.Len())
	cipher.NewCBCEncrypter(block, aesKeyBytes[:aes.BlockSize]).CryptBlocks(ct, buf.Bytes())
	return encodingAESKey, base64.StdEncoding.EncodeToString(ct)
}

func signWeComSHA1ForTest(token, ts, nonce, encrypt string) string {
	parts := []string{token, ts, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

func TestVerifyAndParseIMCallback_AllFourProviders(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tsSec := strconv.FormatInt(now.Unix(), 10)
	tsMs := strconv.FormatInt(now.UnixMilli(), 10)

	t.Run("slack valid form-encoded raw body", func(t *testing.T) {
		payloadJSON := `{"type":"block_actions","trigger_id":"trig-1","team":{"id":"T_CORP_1"},"user":{"id":"U_OP_1"},"actions":[{"action_id":"controlhub_approve","action_ts":"1797000000.001","value":"{\"entityType\":\"change_request\",\"entityId\":42,\"action\":\"approve\"}"}]}`
		rawBody := []byte(url.Values{"payload": {payloadJSON}}.Encode())
		secret := "slack-signing-secret-xyz"
		headers := IMCallbackHeaders{
			ContentType:    "application/x-www-form-urlencoded",
			SlackTimestamp: tsSec,
			SlackSignature: signSlackForTest(secret, tsSec, rawBody),
		}
		got, err := VerifyAndParseIMCallback(model.IMProviderSlack, secret, "", "T_CORP_1", headers, rawBody, now)
		if err != nil {
			t.Fatalf("VerifyAndParseIMCallback slack: %v", err)
		}
		if got.ExternalUserID != "U_OP_1" || got.EntityType != model.IMCallbackEntityChangeRequest || got.EntityID != 42 || got.Action != model.IMCallbackActionApprove {
			t.Fatalf("unexpected slack parse result: %+v", got)
		}

		// Tampered tenant must fail with uniform ErrIMCallbackUnauthorized.
		if _, err := VerifyAndParseIMCallback(model.IMProviderSlack, secret, "", "T_OTHER", headers, rawBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("wrong tenant err = %v, want ErrIMCallbackUnauthorized", err)
		}
		// Stale timestamp (>300s) must fail with ErrIMCallbackUnauthorized.
		staleTS := strconv.FormatInt(now.Add(-301*time.Second).Unix(), 10)
		staleHeaders := headers
		staleHeaders.SlackTimestamp = staleTS
		staleHeaders.SlackSignature = signSlackForTest(secret, staleTS, rawBody)
		if _, err := VerifyAndParseIMCallback(model.IMProviderSlack, secret, "", "T_CORP_1", staleHeaders, rawBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("stale ts err = %v, want ErrIMCallbackUnauthorized", err)
		}
	})

	t.Run("v1.23.0 multi-stage stepOrder JSON and 6-part WeCom key parsing with distinct nonces", func(t *testing.T) {
		payloadS1 := `{"type":"block_actions","trigger_id":"trig-stage","team":{"id":"T_CORP_1"},"user":{"id":"U_OP_1"},"actions":[{"action_id":"controlhub_approve","action_ts":"1797000000.001","value":"{\"entityType\":\"change_request\",\"entityId\":42,\"entityVersion\":2,\"stepOrder\":1,\"action\":\"approve\"}"}]}`
		payloadS2 := `{"type":"block_actions","trigger_id":"trig-stage","team":{"id":"T_CORP_1"},"user":{"id":"U_OP_1"},"actions":[{"action_id":"controlhub_approve","action_ts":"1797000000.001","value":"{\"entityType\":\"change_request\",\"entityId\":42,\"entityVersion\":3,\"stepOrder\":2,\"action\":\"approve\"}"}]}`
		secret := "slack-stage-secret"
		raw1 := []byte(url.Values{"payload": {payloadS1}}.Encode())
		raw2 := []byte(url.Values{"payload": {payloadS2}}.Encode())
		got1, err := VerifyAndParseIMCallback(model.IMProviderSlack, secret, "", "T_CORP_1", IMCallbackHeaders{
			ContentType: "application/x-www-form-urlencoded", SlackTimestamp: tsSec, SlackSignature: signSlackForTest(secret, tsSec, raw1),
		}, raw1, now)
		if err != nil || got1.StepOrder != 1 || got1.ExpectedVersion != 2 {
			t.Fatalf("stage 1 slack parse = %+v err=%v", got1, err)
		}
		got2, err := VerifyAndParseIMCallback(model.IMProviderSlack, secret, "", "T_CORP_1", IMCallbackHeaders{
			ContentType: "application/x-www-form-urlencoded", SlackTimestamp: tsSec, SlackSignature: signSlackForTest(secret, tsSec, raw2),
		}, raw2, now)
		if err != nil || got2.StepOrder != 2 || got2.ExpectedVersion != 3 {
			t.Fatalf("stage 2 slack parse = %+v err=%v", got2, err)
		}
		if got1.NonceSeed == got2.NonceSeed {
			t.Fatalf("stage 1 and stage 2 must produce distinct NonceSeed: %q", got1.NonceSeed)
		}

		// 6-part WeCom key parsing: ch:<entityType>:<entityId>:<entityVersion>:<stepOrder>:<action>
		wecomAct, err := parseIMActionValue("ch:change_request:42:3:2:approve")
		if err != nil || wecomAct.EntityType != model.IMCallbackEntityChangeRequest || wecomAct.EntityID != 42 || wecomAct.EntityVersion != 3 || wecomAct.StepOrder != 2 || wecomAct.Action != model.IMCallbackActionApprove {
			t.Fatalf("6-part WeCom parse = %+v err=%v", wecomAct, err)
		}
		// Reject invalid stepOrder > 3.
		if _, err := parseIMActionValue("ch:change_request:42:3:4:approve"); err == nil {
			t.Fatal("expected stepOrder=4 to fail validation")
		}
	})

	t.Run("feishu signed callback and url_verification challenge", func(t *testing.T) {
		secret := "feishu-encrypt-key-abc"
		nonce := "nonce-777"
		challengeBody := []byte(`{"type":"url_verification","challenge":"ch_abc_123","token":"feishu-ver-tok"}`)
		// Unsigned request MUST be rejected even with matching verification token!
		if _, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", IMCallbackHeaders{}, challengeBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("unsigned feishu url_verification err = %v, want ErrIMCallbackUnauthorized", err)
		}
		headers := IMCallbackHeaders{
			LarkTimestamp: tsSec,
			LarkNonce:     nonce,
			LarkSignature: signFeishuForTest(secret, tsSec, nonce, challengeBody),
		}
		chal, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", headers, challengeBody, now)
		if err != nil || !chal.IsChallenge || chal.Challenge != "ch_abc_123" {
			t.Fatalf("feishu url_verification = (%+v, %v), want IsChallenge=true", chal, err)
		}

		actionBody := []byte(`{"header":{"event_id":"ev_feishu_1","tenant_key":"tenant_feishu_1","token":"feishu-ver-tok"},"event":{"operator":{"open_id":"ou_reviewer_1"},"action":{"value":{"entityType":"runbook_execution","entityId":9,"action":"reject","reason":"not ready"}}}}`)
		headers.LarkSignature = signFeishuForTest(secret, tsSec, nonce, actionBody)
		got, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", headers, actionBody, now)
		if err != nil {
			t.Fatalf("feishu action callback: %v", err)
		}
		if got.ExternalUserID != "ou_reviewer_1" || got.EntityType != model.IMCallbackEntityRunbookExecution || got.EntityID != 9 || got.Action != model.IMCallbackActionReject || got.Reason != "not ready" {
			t.Fatalf("unexpected feishu parsed action: %+v", got)
		}

		// P0-2: X-Lark-Signature signed with plaintext verificationToken MUST be rejected!
		forgedHeaders := IMCallbackHeaders{
			LarkTimestamp: tsSec,
			LarkNonce:     nonce,
			LarkSignature: signFeishuForTest("feishu-ver-tok", tsSec, nonce, actionBody),
		}
		if _, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", forgedHeaders, actionBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("feishu action signed with verificationToken err = %v, want ErrIMCallbackUnauthorized", err)
		}
		forgedChalHeaders := IMCallbackHeaders{
			LarkTimestamp: tsSec,
			LarkNonce:     nonce,
			LarkSignature: signFeishuForTest("feishu-ver-tok", tsSec, nonce, challengeBody),
		}
		if _, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", forgedChalHeaders, challengeBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("feishu challenge signed with verificationToken err = %v, want ErrIMCallbackUnauthorized", err)
		}

		// P0-2: When verificationToken is configured, omitting or mismatching token MUST fail on BOTH challenge and action events!
		chalNoTok := []byte(`{"type":"url_verification","challenge":"ch_abc_123"}`)
		headers.LarkSignature = signFeishuForTest(secret, tsSec, nonce, chalNoTok)
		if _, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", headers, chalNoTok, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("feishu challenge omitting token err = %v, want ErrIMCallbackUnauthorized", err)
		}
		actionNoTok := []byte(`{"header":{"event_id":"ev_feishu_2","tenant_key":"tenant_feishu_1"},"event":{"operator":{"open_id":"ou_reviewer_1"},"action":{"value":{"entityType":"runbook_execution","entityId":9,"action":"reject"}}}}`)
		headers.LarkSignature = signFeishuForTest(secret, tsSec, nonce, actionNoTok)
		if _, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", headers, actionNoTok, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("feishu action omitting token err = %v, want ErrIMCallbackUnauthorized", err)
		}
		actionWrongTok := []byte(`{"header":{"event_id":"ev_feishu_3","tenant_key":"tenant_feishu_1","token":"wrong-tok"},"event":{"operator":{"open_id":"ou_reviewer_1"},"action":{"value":{"entityType":"runbook_execution","entityId":9,"action":"reject"}}}}`)
		headers.LarkSignature = signFeishuForTest(secret, tsSec, nonce, actionWrongTok)
		if _, err := VerifyAndParseIMCallback(model.IMProviderFeishu, secret, "feishu-ver-tok", "tenant_feishu_1", headers, actionWrongTok, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("feishu action wrong token err = %v, want ErrIMCallbackUnauthorized", err)
		}
	})

	t.Run("wecom encrypted AES-256-CBC + SHA1 envelope and HMAC mode", func(t *testing.T) {
		token := "wecom-callback-token"
		nonce := "wecom-nonce-99"
		aesKey := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 8)
		innerXML := []byte(`<xml><ToUserName><![CDATA[ww_corp_01]]></ToUserName><FromUserName><![CDATA[zhangsan]]></FromUserName><EventKey><![CDATA[ch:change_request:15:approve]]></EventKey><TaskId><![CDATA[task-15]]></TaskId></xml>`)
		encAESKey, encB64 := encryptWeComForTest(t, aesKey, innerXML, "ww_corp_01")
		outerXML := []byte(fmt.Sprintf(`<xml><Encrypt><![CDATA[%s]]></Encrypt></xml>`, encB64))
		headers := IMCallbackHeaders{
			WeComMsgSignature: signWeComSHA1ForTest(token, tsSec, nonce, encB64),
			WeComTimestamp:    tsSec,
			WeComNonce:        nonce,
		}
		got, err := VerifyAndParseIMCallback(model.IMProviderWeCom, token, encAESKey, "ww_corp_01", headers, outerXML, now)
		if err != nil {
			t.Fatalf("wecom encrypted callback: %v", err)
		}
		if got.ExternalUserID != "zhangsan" || got.EntityType != model.IMCallbackEntityChangeRequest || got.EntityID != 15 || got.Action != model.IMCallbackActionApprove {
			t.Fatalf("unexpected wecom parsed: %+v", got)
		}

		// Wrong expected CorpID must be rejected even with valid AES key.
		if _, err := VerifyAndParseIMCallback(model.IMProviderWeCom, token, encAESKey, "ww_corp_other", headers, outerXML, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("wecom wrong corpId err = %v, want ErrIMCallbackUnauthorized", err)
		}

		// Signed HMAC JSON mode:
		hmacBody := []byte(`{"corpId":"ww_corp_01","userId":"lisi","taskId":"t-22","eventKey":"ch:query_access_request:22:approve"}`)
		mac := hmac.New(sha256.New, []byte(token))
		_, _ = mac.Write([]byte(tsSec + "." + nonce + "." + string(hmacBody)))
		hmacHeaders := IMCallbackHeaders{
			WeComHMACTimestamp: tsSec,
			WeComHMACNonce:     nonce,
			WeComHMACSignature: "sha256=" + hex.EncodeToString(mac.Sum(nil)),
		}
		got2, err := VerifyAndParseIMCallback(model.IMProviderWeCom, token, "", "ww_corp_01", hmacHeaders, hmacBody, now)
		if err != nil || got2.ExternalUserID != "lisi" || got2.EntityType != model.IMCallbackEntityQueryAccessRequest || got2.EntityID != 22 {
			t.Fatalf("wecom hmac mode = (%+v, %v)", got2, err)
		}
		// P2-5: When EncodingAESKey is configured, silent downgrade to plaintext HMAC MUST be rejected!
		if _, err := VerifyAndParseIMCallback(model.IMProviderWeCom, token, encAESKey, "ww_corp_01", hmacHeaders, hmacBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("wecom plaintext downgrade with AES key configured err = %v, want ErrIMCallbackUnauthorized", err)
		}
		// P1-3: Huge uint32 msgLen (0xffffffff) in decrypted WeCom envelope must fail cleanly without overflow/panic.
		var overflowPlain bytes.Buffer
		overflowPlain.Write(bytes.Repeat([]byte{0x42}, 16))
		overflowPlain.Write([]byte{0xff, 0xff, 0xff, 0xff})
		overflowPlain.WriteString("ww_corp_01")
		padLen := 32 - (overflowPlain.Len() % 32)
		overflowPlain.Write(bytes.Repeat([]byte{byte(padLen)}, padLen))
		blk, _ := aes.NewCipher(aesKey)
		ctOverflow := make([]byte, overflowPlain.Len())
		cipher.NewCBCEncrypter(blk, aesKey[:aes.BlockSize]).CryptBlocks(ctOverflow, overflowPlain.Bytes())
		if _, _, err := decryptWeComAES(encAESKey, base64.StdEncoding.EncodeToString(ctOverflow)); err == nil {
			t.Fatal("expected decryptWeComAES to reject 0xffffffff msgLen cleanly")
		}
	})

	t.Run("dingtalk requires signed raw body + rejects timestamp-only and disallowed actions", func(t *testing.T) {
		secret := "ding-app-secret-01"
		body, _ := json.Marshal(map[string]any{
			"corpId":     "ding_corp_1",
			"userId":     "dt_user_7",
			"outTrackId": "track-99",
			"value": map[string]any{
				"entityType": "change_request",
				"entityId":   77,
				"action":     "approve",
			},
		})
		// Timestamp-only DingTalk headers (without X-ControlHub-Body-Signature) MUST be rejected!
		tsOnlyHeaders := IMCallbackHeaders{
			DingTalkTimestamp: tsMs,
			DingTalkSign:      signDingTalkForTest(secret, tsMs),
		}
		if _, err := VerifyAndParseIMCallback(model.IMProviderDingTalk, secret, "", "ding_corp_1", tsOnlyHeaders, body, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("dingtalk timestamp-only callback err = %v, want ErrIMCallbackUnauthorized", err)
		}

		// Valid timestamp + sign + body signature succeeds.
		headers := IMCallbackHeaders{
			DingTalkTimestamp:     tsMs,
			DingTalkSign:          signDingTalkForTest(secret, tsMs),
			DingTalkBodySignature: signDingTalkBodyForTest(secret, tsMs, body),
		}
		got, err := VerifyAndParseIMCallback(model.IMProviderDingTalk, secret, "", "ding_corp_1", headers, body, now)
		if err != nil {
			t.Fatalf("dingtalk valid signed-body callback: %v", err)
		}
		if got.ExternalUserID != "dt_user_7" || got.EntityID != 77 || got.Action != model.IMCallbackActionApprove {
			t.Fatalf("unexpected dingtalk parsed: %+v", got)
		}

		// Tampering body bytes while reusing valid timestamp+sign+original body sig MUST fail!
		tamperedBody := bytes.Replace(body, []byte(`"entityId":77`), []byte(`"entityId":88`), 1)
		if _, err := VerifyAndParseIMCallback(model.IMProviderDingTalk, secret, "", "ding_corp_1", headers, tamperedBody, now); !errors.Is(err, ErrIMCallbackUnauthorized) {
			t.Fatalf("dingtalk tampered body err = %v, want ErrIMCallbackUnauthorized", err)
		}

		// Disallowed mutating/dispatch actions via IM MUST return ErrIMCallbackProductionForbidden!
		for _, forbiddenAction := range []string{"start", "execute", "dispatch", "freeze_override", "promote", "complete"} {
			badBody, _ := json.Marshal(map[string]any{
				"corpId":     "ding_corp_1",
				"userId":     "dt_user_7",
				"outTrackId": "track-" + forbiddenAction,
				"value": map[string]any{
					"entityType": "change_request",
					"entityId":   77,
					"action":     forbiddenAction,
				},
			})
			badHeaders := IMCallbackHeaders{
				DingTalkTimestamp:     tsMs,
				DingTalkSign:          signDingTalkForTest(secret, tsMs),
				DingTalkBodySignature: signDingTalkBodyForTest(secret, tsMs, badBody),
			}
			if _, err := VerifyAndParseIMCallback(model.IMProviderDingTalk, secret, "", "ding_corp_1", badHeaders, badBody, now); !errors.Is(err, ErrIMCallbackProductionForbidden) {
				t.Fatalf("action %q err = %v, want ErrIMCallbackProductionForbidden", forbiddenAction, err)
			}
		}
	})
}

func FuzzVerifyAndParseIMCallback(f *testing.F) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tsSec := strconv.FormatInt(now.Unix(), 10)
	tsMs := strconv.FormatInt(now.UnixMilli(), 10)
	f.Add(uint8(0), "sec", "T1", tsSec, "nonce", []byte(`payload=%7B%7D`))
	f.Add(uint8(1), "sec", "T1", tsSec, "nonce", []byte(`{"type":"url_verification","challenge":"abc"}`))
	f.Add(uint8(2), "sec", "T1", tsSec, "nonce", []byte(`<xml><Encrypt>bad</Encrypt></xml>`))
	f.Add(uint8(3), "sec", "T1", tsMs, "nonce", []byte(`{"corpId":"T1","userId":"u1","value":{"entityType":"change_request","entityId":1,"action":"approve"}}`))

	providers := []string{model.IMProviderSlack, model.IMProviderFeishu, model.IMProviderWeCom, model.IMProviderDingTalk}
	f.Fuzz(func(t *testing.T, providerIdx uint8, secret, tenant, ts, nonce string, rawBody []byte) {
		p := providers[int(providerIdx)%len(providers)]
		h := IMCallbackHeaders{
			ContentType:           "application/x-www-form-urlencoded",
			SlackTimestamp:        ts,
			SlackSignature:        signSlackForTest(secret, ts, rawBody),
			LarkTimestamp:         ts,
			LarkNonce:             nonce,
			LarkSignature:         signFeishuForTest(secret, ts, nonce, rawBody),
			WeComHMACTimestamp:    ts,
			WeComHMACNonce:        nonce,
			DingTalkTimestamp:     ts,
			DingTalkSign:          signDingTalkForTest(secret, ts),
			DingTalkBodySignature: signDingTalkBodyForTest(secret, ts, rawBody),
		}
		_, _ = VerifyAndParseIMCallback(p, secret, secret, tenant, h, rawBody, now)
	})
}

func TestVerifyAndParseIMCallback_EntityVersionBinding(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tsSec := strconv.FormatInt(now.Unix(), 10)
	tsMs := strconv.FormatInt(now.UnixMilli(), 10)

	// 1. Slack JSON value with entityVersion=5.
	slackPayload := `{"type":"block_actions","trigger_id":"trig-v5","team":{"id":"T_CORP_1"},"user":{"id":"U_OP_1"},"actions":[{"action_id":"controlhub_approve","action_ts":"1797000001.001","value":"{\"entityType\":\"change_request\",\"entityId\":42,\"entityVersion\":5,\"action\":\"approve\"}"}]}`
	slackRaw := []byte(url.Values{"payload": {slackPayload}}.Encode())
	slackGot, err := VerifyAndParseIMCallback(model.IMProviderSlack, "slack-sec", "", "T_CORP_1", IMCallbackHeaders{
		ContentType:    "application/x-www-form-urlencoded",
		SlackTimestamp: tsSec,
		SlackSignature: signSlackForTest("slack-sec", tsSec, slackRaw),
	}, slackRaw, now)
	if err != nil || slackGot.ExpectedVersion != 5 || slackGot.EntityID != 42 {
		t.Fatalf("slack versioned parse = (%+v, %v), want ExpectedVersion=5", slackGot, err)
	}

	// 2. Feishu action object with entityVersion=7.
	feishuRaw := []byte(`{"header":{"event_id":"ev_v7","tenant_key":"tenant_f","token":"ver_tok"},"event":{"operator":{"open_id":"ou_1"},"action":{"value":{"entityType":"change_request","entityId":42,"entityVersion":7,"action":"approve"}}}}`)
	feishuGot, err := VerifyAndParseIMCallback(model.IMProviderFeishu, "feishu-key", "ver_tok", "tenant_f", IMCallbackHeaders{
		LarkTimestamp: tsSec,
		LarkNonce:     "nonce-v7",
		LarkSignature: signFeishuForTest("feishu-key", tsSec, "nonce-v7", feishuRaw),
	}, feishuRaw, now)
	if err != nil || feishuGot.ExpectedVersion != 7 {
		t.Fatalf("feishu versioned parse = (%+v, %v), want ExpectedVersion=7", feishuGot, err)
	}

	// 3. WeCom 5-part compact key ch:change_request:42:9:approve AND invalid version=0 rejection.
	act5, err := parseIMActionValue("ch:change_request:42:9:approve")
	if err != nil || act5.EntityID != 42 || act5.EntityVersion != 9 || act5.Action != "approve" {
		t.Fatalf("parseIMActionValue 5-part = (%+v, %v)", act5, err)
	}
	act4, err := parseIMActionValue("ch:change_request:42:approve")
	if err != nil || act4.EntityID != 42 || act4.EntityVersion != 0 || act4.Action != "approve" {
		t.Fatalf("parseIMActionValue 4-part legacy = (%+v, %v)", act4, err)
	}
	if _, err := parseIMActionValue("ch:change_request:42:0:approve"); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("parseIMActionValue version=0 err = %v, want ErrValidationFailed", err)
	}

	// 4. DingTalk JSON payload with entityVersion=11.
	dingBody := []byte(`{"corpId":"ding_c","userId":"dt_1","outTrackId":"trk_v11","value":{"entityType":"change_request","entityId":42,"entityVersion":11,"action":"reject","reason":"stale"}}`)
	dingGot, err := VerifyAndParseIMCallback(model.IMProviderDingTalk, "ding-sec", "", "ding_c", IMCallbackHeaders{
		DingTalkTimestamp:     tsMs,
		DingTalkSign:          signDingTalkForTest("ding-sec", tsMs),
		DingTalkBodySignature: signDingTalkBodyForTest("ding-sec", tsMs, dingBody),
	}, dingBody, now)
	if err != nil || dingGot.ExpectedVersion != 11 || dingGot.Action != model.IMCallbackActionReject {
		t.Fatalf("dingtalk versioned parse = (%+v, %v), want ExpectedVersion=11", dingGot, err)
	}
}
