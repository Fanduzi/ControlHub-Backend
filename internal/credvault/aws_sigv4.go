package credvault

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

const awsKMSServiceName = "kms"

// SignAWSKMSRequest signs an AWS KMS JSON-RPC 1.1 request using standalone
// pure-Go AWS Signature Version 4 (AWS4-HMAC-SHA256) with zero external SDK
// dependencies. It canonically signs content-type, host, x-amz-content-sha256,
// x-amz-date, x-amz-target, and optional x-amz-security-token.
func SignAWSKMSRequest(
	req *http.Request,
	payload []byte,
	accessKeyID string,
	secretAccessKey string,
	sessionToken string,
	region string,
	now time.Time,
) {
	nowUTC := now.UTC()
	amzDate := nowUTC.Format("20060102T150405Z")
	dateStamp := nowUTC.Format("20060102")

	payloadSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadSum[:])

	host := strings.ToLower(strings.TrimSpace(req.Host))
	if host == "" {
		host = strings.ToLower(strings.TrimSpace(req.URL.Host))
	}
	req.Host = host
	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}

	headerNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if strings.TrimSpace(req.Header.Get("Content-Type")) != "" {
		headerNames = append(headerNames, "content-type")
	}
	if strings.TrimSpace(req.Header.Get("X-Amz-Target")) != "" {
		headerNames = append(headerNames, "x-amz-target")
	}
	if sessionToken != "" {
		headerNames = append(headerNames, "x-amz-security-token")
	}
	sort.Strings(headerNames)

	var canonHeaders strings.Builder
	for _, k := range headerNames {
		val := strings.TrimSpace(req.Header.Get(k))
		if k == "host" {
			val = host
		}
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(collapseSigV4Spaces(val))
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		"", // KMS JSON-RPC 1.1 POST / uses empty query string
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, awsKMSServiceName)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := sigV4HMAC([]byte("AWS4"+secretAccessKey), dateStamp)
	kRegion := sigV4HMAC(kDate, region)
	kService := sigV4HMAC(kRegion, awsKMSServiceName)
	kSigning := sigV4HMAC(kService, "aws4_request")
	signature := hex.EncodeToString(sigV4HMAC(kSigning, stringToSign))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKeyID, credentialScope, signedHeaders, signature,
	)
	req.Header.Set("Authorization", authHeader)
}

func sigV4HMAC(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func collapseSigV4Spaces(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}
