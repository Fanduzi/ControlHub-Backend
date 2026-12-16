// Package dataclassification classifies relational table and column metadata
// into closed sensitive-data categories using zero row reads.
package dataclassification

import (
	"slices"
	"strings"
	"unicode"
)

// RuleVersion identifies the deterministic classification rule catalog.
const RuleVersion = "v1"

// Closed rule identifiers matching ColumnClassification.RuleID.
const (
	RulePIIEmail       = "pii_email"
	RulePIIPhone       = "pii_phone"
	RulePIINationalID  = "pii_national_id"
	RulePIIPersonName  = "pii_person_name"
	RulePIIAddress     = "pii_address"
	RuleFinancial      = "financial_account"
	RuleCredential     = "credential_secret"
	RuleAuthIdentifier = "auth_identifier"
)

// Closed classification categories.
const (
	CategoryPII        = "pii"
	CategoryFinancial  = "financial"
	CategoryCredential = "credential"
	CategoryAuth       = "auth"
)

// Closed severity/confidence levels.
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
)

// ColumnMetadata carries metadata-only inputs (never live cell values).
type ColumnMetadata struct {
	TableName  string
	ColumnName string
	DataType   string
	Comment    string
}

// Match describes one deterministic classification hit.
type Match struct {
	RuleID         string
	Category       string
	Confidence     string
	Reason         string
	CredentialRisk bool
}

var nonSensitivePrefixes = []string{
	"is_", "has_", "can_", "enable_", "allow_",
}

var nonSensitiveSuffixes = []string{
	"_at", "_time", "_ts", "_date", "_count", "_cnt", "_num", "_verified",
	"_confirmed", "_enabled", "_flag", "_status", "_type", "_mode",
	"_version", "_length", "_size", "_score", "_level", "_order",
}

// Classify inspects table, column, type, and optional comment metadata to detect
// sensitive personal, financial, authentication, or credential fields with zero
// row sampling.
func Classify(col ColumnMetadata) (Match, bool) {
	colLower := strings.ToLower(strings.TrimSpace(col.ColumnName))
	if colLower == "" {
		return Match{}, false
	}
	if colLower == "id" || colLower == "created_by" || colLower == "updated_by" || colLower == "deleted_by" {
		return Match{}, false
	}
	for _, p := range nonSensitivePrefixes {
		if strings.HasPrefix(colLower, p) {
			return Match{}, false
		}
	}
	for _, s := range nonSensitiveSuffixes {
		if strings.HasSuffix(colLower, s) && !strings.Contains(colLower, "secret") && !strings.Contains(colLower, "password") {
			if s == "_num" && hasSensitiveNumStem(colLower) {
				continue
			}
			return Match{}, false
		}
	}

	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	if isPureBooleanType(dt) || isTemporalType(dt) {
		return Match{}, false
	}

	tokens := splitIdentifierTokens(col.ColumnName)
	tableTokens := splitIdentifierTokens(col.TableName)
	joined := strings.Join(tokens, "_")
	comment := strings.ToLower(strings.TrimSpace(col.Comment))

	// Check credential secrets highest priority (must never stay exposed raw).
	if matchCredentialSecret(joined, tokens, comment) {
		return Match{
			RuleID:         RuleCredential,
			Category:       CategoryCredential,
			Confidence:     ConfidenceHigh,
			Reason:         "column metadata indicates secret/credential material",
			CredentialRisk: true,
		}, true
	}

	if isStringLikeOrUnknown(dt) || isNumericAccountType(dt) {
		if matchNationalID(joined, tokens, comment) {
			return Match{
				RuleID:     RulePIINationalID,
				Category:   CategoryPII,
				Confidence: ConfidenceHigh,
				Reason:     "column metadata indicates government/national identity number",
			}, true
		}
		if matchFinancialAccount(joined, tokens, comment) {
			return Match{
				RuleID:     RuleFinancial,
				Category:   CategoryFinancial,
				Confidence: ConfidenceHigh,
				Reason:     "column metadata indicates payment card or financial account identifier",
			}, true
		}
	}

	if isStringLikeOrUnknown(dt) {
		if matchEmail(joined, tokens, comment) {
			return Match{
				RuleID:     RulePIIEmail,
				Category:   CategoryPII,
				Confidence: ConfidenceHigh,
				Reason:     "column metadata indicates personal email address",
			}, true
		}
		if matchPhone(joined, tokens, comment) {
			return Match{
				RuleID:     RulePIIPhone,
				Category:   CategoryPII,
				Confidence: ConfidenceHigh,
				Reason:     "column metadata indicates phone or mobile number",
			}, true
		}
		if matchAddress(joined, tokens, comment) {
			return Match{
				RuleID:     RulePIIAddress,
				Category:   CategoryPII,
				Confidence: ConfidenceMedium,
				Reason:     "column metadata indicates physical street or home address",
			}, true
		}
		if matchPersonName(joined, tokens, tableTokens, comment) {
			return Match{
				RuleID:     RulePIIPersonName,
				Category:   CategoryPII,
				Confidence: ConfidenceMedium,
				Reason:     "column metadata indicates personal name",
			}, true
		}
		if matchAuthIdentifier(joined, tokens, comment) {
			return Match{
				RuleID:     RuleAuthIdentifier,
				Category:   CategoryAuth,
				Confidence: ConfidenceMedium,
				Reason:     "column metadata indicates external SSO/open/union authentication identifier",
			}, true
		}
	}

	return Match{}, false
}

func matchCredentialSecret(joined string, tokens []string, comment string) bool {
	if strings.HasSuffix(joined, "_hash") || strings.HasSuffix(joined, "_digest") {
		if hasAnyToken(tokens, "password", "passwd", "passphrase", "secret", "token", "pin", "otp") {
			return true
		}
	}
	if hasAnyToken(tokens, "password", "passwd", "passphrase", "totp", "mnemonic") {
		return true
	}
	if hasAnyToken(tokens, "secret") && !hasAnyToken(tokens, "id", "name", "type", "version") {
		return true
	}
	if hasAnyToken(tokens, "private") && hasAnyToken(tokens, "key", "pem") {
		return true
	}
	if hasAnyToken(tokens, "access", "refresh", "auth", "bearer", "session", "api", "webhook", "signing", "encryption", "client", "oauth") &&
		hasAnyToken(tokens, "secret", "token", "key", "credential", "salt") &&
		!hasAnyToken(tokens, "public", "id", "len", "length") {
		return true
	}
	return containsAnyPhrase(comment, "密码", "密钥", "私钥", "access_token", "refresh_token", "api secret")
}

func hasSensitiveNumStem(colLower string) bool {
	for _, kw := range []string{
		"id_card", "idcard", "identity", "passport", "ssn", "national",
		"citizen", "resident", "driver_license", "license", "tax",
		"phone", "mobile", "cellphone", "cell_phone", "tel", "telephone",
		"bank", "card", "credit", "debit", "account", "acct", "routing",
		"iban", "alipay", "wechat",
	} {
		if strings.Contains(colLower, kw) {
			return true
		}
	}
	return colLower == "id_num"
}

func matchNationalID(joined string, tokens []string, comment string) bool {
	if hasAnyExact(joined,
		"ssn", "social_security_number", "national_id",
		"id_card", "id_card_no", "id_card_num", "id_card_number",
		"idcard", "idcard_no", "idcard_num", "idcard_number",
		"id_no", "id_num", "id_number",
		"identity_card", "identity_card_no", "identity_card_num", "identity_card_number", "identity_no",
		"passport", "passport_no", "passport_num", "passport_number",
		"driver_license", "driver_license_no", "driver_license_num", "driver_license_number",
		"tax_id", "tin", "ein", "resident_id", "citizen_id",
	) {
		return true
	}
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i] == "id" && tokens[i+1] == "card" {
			return true
		}
	}
	if hasAnyToken(tokens, "passport", "ssn", "idcard") {
		return true
	}
	if hasAnyToken(tokens, "national", "citizen", "resident", "identity", "tax") && hasAnyToken(tokens, "id", "no", "num", "number", "card", "code") {
		return true
	}
	return containsAnyPhrase(comment, "身份证", "护照号", "社会保障号", "taxpayer id")
}

func matchFinancialAccount(joined string, tokens []string, comment string) bool {
	if hasAnyExact(joined, "iban", "bic", "swift_code", "routing_number", "bank_account", "bank_card", "card_number", "credit_card", "debit_card", "cvv", "cvc", "pan") {
		return true
	}
	if hasAnyToken(tokens, "iban", "cvv", "cvc") {
		return true
	}
	if hasAnyToken(tokens, "bank", "card", "credit", "debit", "account", "acct", "alipay", "wechat") &&
		hasAnyToken(tokens, "no", "num", "number", "card", "acct", "iban", "account") &&
		!hasAnyToken(tokens, "id", "type", "status", "name", "bank_name") {
		return true
	}
	return containsAnyPhrase(comment, "银行卡", "银行账号", "信用卡", "iban")
}

func matchEmail(joined string, tokens []string, comment string) bool {
	if hasAnyExact(joined, "email", "e_mail", "email_address", "mail", "user_email", "contact_email", "work_email", "personal_email") {
		return true
	}
	if hasAnyToken(tokens, "email") && !hasAnyToken(tokens, "domain", "template", "subject", "provider", "host") {
		return true
	}
	return containsAnyPhrase(comment, "邮箱", "电子邮件")
}

func matchPhone(joined string, tokens []string, comment string) bool {
	if hasAnyExact(joined, "phone", "phone_number", "phone_no", "mobile", "mobile_number", "mobile_no", "cellphone", "cell_phone", "tel", "telephone", "contact_phone") {
		return true
	}
	if hasAnyToken(tokens, "phone", "mobile", "cellphone", "telephone") && !hasAnyToken(tokens, "code", "prefix", "country", "brand", "os") {
		return true
	}
	return containsAnyPhrase(comment, "手机号", "联系电话", "移动电话")
}

func matchAddress(joined string, tokens []string, comment string) bool {
	if hasAnyExact(joined, "address", "home_address", "street_address", "mailing_address", "shipping_address", "billing_address", "residential_address", "street", "postal_code", "zip_code") {
		return true
	}
	if hasAnyToken(tokens, "address") && !hasAnyToken(tokens, "ip", "mac", "email", "url", "uri", "wallet", "remote", "server", "host", "bind", "listen", "endpoint") {
		return true
	}
	return containsAnyPhrase(comment, "家庭住址", "收货地址", "通讯地址")
}

func matchPersonName(joined string, tokens, tableTokens []string, comment string) bool {
	if hasAnyExact(joined, "full_name", "real_name", "realname", "legal_name", "first_name", "last_name", "given_name", "family_name", "surname", "middle_name", "legal_person") {
		return true
	}
	if joined == "name" && hasAnyToken(tableTokens, "user", "users", "member", "members", "customer", "customers", "employee", "employees", "person", "persons", "patient", "patients", "contact", "contacts", "profile", "profiles", "account", "accounts") {
		return true
	}
	return containsAnyPhrase(comment, "真实姓名", "用户姓名", "法定代表人")
}

func matchAuthIdentifier(joined string, tokens []string, comment string) bool {
	if hasAnyExact(joined, "openid", "open_id", "unionid", "union_id", "external_sub", "oidc_sub", "saml_name_id", "subject_id", "sso_id", "auth_id") {
		return true
	}
	if hasAnyToken(tokens, "openid", "unionid") {
		return true
	}
	return containsAnyPhrase(comment, "openid", "unionid", "单点登录标识")
}

func splitIdentifierTokens(raw string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(strings.TrimSpace(raw))
	for i, r := range runes {
		if r == '_' || r == '-' || r == '.' || r == ' ' {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			flush()
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur = append(cur, r)
		}
	}
	flush()
	return out
}

func hasAnyToken(tokens []string, candidates ...string) bool {
	for _, t := range tokens {
		if slices.Contains(candidates, t) {
			return true
		}
	}
	return false
}

func hasAnyExact(joined string, candidates ...string) bool {
	return slices.Contains(candidates, joined)
}

func containsAnyPhrase(text string, phrases ...string) bool {
	if text == "" {
		return false
	}
	for _, p := range phrases {
		if strings.Contains(text, p) {
			return true
		}
	}
	return false
}

func isPureBooleanType(dt string) bool {
	return dt == "bool" || dt == "boolean" || strings.HasPrefix(dt, "tinyint(1)")
}

func isTemporalType(dt string) bool {
	return dt == "date" || dt == "time" || strings.HasPrefix(dt, "datetime") || strings.HasPrefix(dt, "timestamp") || dt == "year" || strings.HasPrefix(dt, "interval")
}

func isNumericAccountType(dt string) bool {
	return strings.Contains(dt, "int") || strings.Contains(dt, "numeric") || strings.Contains(dt, "decimal")
}

func isStringLikeOrUnknown(dt string) bool {
	if dt == "" {
		return true
	}
	for _, sub := range []string{"char", "text", "string", "json", "citext", "bytea", "binary", "blob"} {
		if strings.Contains(dt, sub) {
			return true
		}
	}
	return false
}
