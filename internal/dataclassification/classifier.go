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
	RulePIITagged      = "pii_annotated"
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

// Closed match sources indicating which metadata signal triggered classification.
const (
	MatchSourceColumnName    = "column_name"
	MatchSourceColumnComment = "column_comment"
	MatchSourceBusinessNote  = "business_note"
	MatchSourceTag           = "tag"
)

// ColumnMetadata carries metadata-only inputs (never live cell values).
type ColumnMetadata struct {
	TableName    string
	ColumnName   string
	DataType     string
	Comment      string
	BusinessNote string
	Tags         []string
}

// Match describes one deterministic classification hit.
type Match struct {
	RuleID         string
	Category       string
	Confidence     string
	Reason         string
	CredentialRisk bool
	MatchSource    string
}

var nonSensitivePrefixes = []string{
	"is_", "has_", "can_", "enable_", "allow_",
}

var nonSensitiveSuffixes = []string{
	"_at", "_time", "_ts", "_date", "_count", "_cnt", "_num", "_verified",
	"_confirmed", "_enabled", "_flag", "_status", "_type", "_mode",
	"_version", "_length", "_size", "_score", "_level", "_order",
}

// Classify inspects table, column, type, optional SQL comment, and optional
// team Data Dictionary business note / tags metadata to detect sensitive
// personal, financial, authentication, or credential fields with zero row sampling.
func Classify(col ColumnMetadata) (Match, bool) {
	colLower := strings.ToLower(strings.TrimSpace(col.ColumnName))
	if colLower == "" {
		return Match{}, false
	}

	dt := strings.ToLower(strings.TrimSpace(col.DataType))
	if isPureBooleanType(dt) || isTemporalType(dt) {
		return Match{}, false
	}

	businessNote := strings.ToLower(strings.TrimSpace(col.BusinessNote))
	normTags := normalizeTags(col.Tags)
	hasDictionaryAnnotations := businessNote != "" || len(normTags) > 0

	nameSuppressed := isNoiseColumnName(colLower)
	if nameSuppressed && !hasDictionaryAnnotations {
		return Match{}, false
	}

	tokens := splitIdentifierTokens(col.ColumnName)
	tableTokens := splitIdentifierTokens(col.TableName)
	joined := strings.Join(tokens, "_")
	comment := strings.ToLower(strings.TrimSpace(col.Comment))

	// Check credential secrets highest priority (must never stay exposed raw).
	if src, hit := matchCredentialSecretWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
		return Match{
			RuleID:         RuleCredential,
			Category:       CategoryCredential,
			Confidence:     ConfidenceHigh,
			Reason:         reasonForSource("secret/credential material", src),
			CredentialRisk: true,
			MatchSource:    src,
		}, true
	}

	stringLike := isStringLikeOrUnknown(dt)
	numericLike := isNumericAccountType(dt)
	uuidLike := isUUIDType(dt)

	if stringLike || numericLike {
		if src, hit := matchNationalIDWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIINationalID,
				Category:    CategoryPII,
				Confidence:  ConfidenceHigh,
				Reason:      reasonForSource("government/national identity number", src),
				MatchSource: src,
			}, true
		}
		if src, hit := matchFinancialAccountWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RuleFinancial,
				Category:    CategoryFinancial,
				Confidence:  ConfidenceHigh,
				Reason:      reasonForSource("payment card or financial account identifier", src),
				MatchSource: src,
			}, true
		}
	}

	if stringLike {
		if src, hit := matchEmailWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIIEmail,
				Category:    CategoryPII,
				Confidence:  ConfidenceHigh,
				Reason:      reasonForSource("personal email address", src),
				MatchSource: src,
			}, true
		}
		if src, hit := matchPhoneWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIIPhone,
				Category:    CategoryPII,
				Confidence:  ConfidenceHigh,
				Reason:      reasonForSource("phone or mobile number", src),
				MatchSource: src,
			}, true
		}
		if src, hit := matchAddressWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIIAddress,
				Category:    CategoryPII,
				Confidence:  ConfidenceMedium,
				Reason:      reasonForSource("physical street or home address", src),
				MatchSource: src,
			}, true
		}
		if src, hit := matchPersonNameWithSource(nameSuppressed, joined, tokens, tableTokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIIPersonName,
				Category:    CategoryPII,
				Confidence:  ConfidenceMedium,
				Reason:      reasonForSource("personal name", src),
				MatchSource: src,
			}, true
		}
		if src, hit := matchAuthIdentifierWithSource(nameSuppressed, joined, tokens, comment, businessNote, normTags); hit {
			return Match{
				RuleID:      RuleAuthIdentifier,
				Category:    CategoryAuth,
				Confidence:  ConfidenceMedium,
				Reason:      reasonForSource("external SSO/open/union authentication identifier", src),
				MatchSource: src,
			}, true
		}
	} else if numericLike && hasDictionaryAnnotations {
		// Allow team business notes / tags to classify numeric-typed cryptic columns
		// such as BIGINT mobile numbers annotated as "用户手机号".
		if src, hit := matchPhoneByAnnotations(businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIIPhone,
				Category:    CategoryPII,
				Confidence:  ConfidenceHigh,
				Reason:      reasonForSource("phone or mobile number", src),
				MatchSource: src,
			}, true
		}
	}

	if hasDictionaryAnnotations && (stringLike || numericLike || uuidLike) {
		if src, hit := matchGenericPIIAnnotation(businessNote, normTags); hit {
			return Match{
				RuleID:      RulePIITagged,
				Category:    CategoryPII,
				Confidence:  ConfidenceMedium,
				Reason:      reasonForSource("sensitive PII field", src),
				MatchSource: src,
			}, true
		}
	}

	return Match{}, false
}

func isNoiseColumnName(colLower string) bool {
	if colLower == "id" || colLower == "created_by" || colLower == "updated_by" || colLower == "deleted_by" {
		return true
	}
	for _, p := range nonSensitivePrefixes {
		if strings.HasPrefix(colLower, p) {
			return true
		}
	}
	for _, s := range nonSensitiveSuffixes {
		if strings.HasSuffix(colLower, s) && !strings.Contains(colLower, "secret") && !strings.Contains(colLower, "password") {
			if s == "_num" && hasSensitiveNumStem(colLower) {
				continue
			}
			return true
		}
	}
	return false
}

func reasonForSource(subject, src string) string {
	switch src {
	case MatchSourceBusinessNote:
		return "data dictionary business note indicates " + subject
	case MatchSourceTag:
		return "data dictionary tag indicates " + subject
	case MatchSourceColumnComment:
		return "column comment indicates " + subject
	default:
		return "column metadata indicates " + subject
	}
}

func resolveMatchSource(nameHit, commentHit, noteHit, tagHit bool) (string, bool) {
	switch {
	case nameHit:
		return MatchSourceColumnName, true
	case commentHit:
		return MatchSourceColumnComment, true
	case noteHit:
		return MatchSourceBusinessNote, true
	case tagHit:
		return MatchSourceTag, true
	default:
		return "", false
	}
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		v := strings.ToLower(strings.TrimSpace(t))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func hasAnyTag(tags []string, candidates ...string) bool {
	for _, t := range tags {
		if slices.Contains(candidates, t) {
			return true
		}
	}
	return false
}

func matchCredentialSecretWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && matchCredentialSecretName(joined, tokens)
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "密码", "密钥", "私钥", "access_token", "refresh_token", "api secret")
	noteHit := containsAnyPhrase(businessNote, "密码", "密钥", "私钥", "口令", "access_token", "refresh_token", "api secret", "api key", "private key", "password", "secret key")
	tagHit := hasAnyTag(tags, "secret", "credential", "credentials", "password", "密钥", "密码", "私钥")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchCredentialSecretName(joined string, tokens []string) bool {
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
	return false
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

func matchNationalIDWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && matchNationalIDName(joined, tokens)
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "身份证", "护照号", "社会保障号", "taxpayer id")
	noteHit := containsAnyPhrase(businessNote, "身份证", "证件号", "护照号", "护照", "社会保障号", "taxpayer id", "national id", "id card", "ssn", "passport")
	tagHit := hasAnyTag(tags, "national_id", "id_card", "ssn", "passport", "身份证", "证件号")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchNationalIDName(joined string, tokens []string) bool {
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
	return false
}

func matchFinancialAccountWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && matchFinancialAccountName(joined, tokens)
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "银行卡", "银行账号", "信用卡", "iban")
	noteHit := containsAnyPhrase(businessNote, "银行卡", "银行账号", "信用卡", "借记卡", "iban", "bank card", "bank account", "credit card", "payment card")
	tagHit := hasAnyTag(tags, "financial", "bank_card", "bank_account", "payment", "pci", "银行卡", "金融")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchFinancialAccountName(joined string, tokens []string) bool {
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
	return false
}

func matchEmailWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && (hasAnyExact(joined, "email", "e_mail", "email_address", "mail", "user_email", "contact_email", "work_email", "personal_email") ||
		(hasAnyToken(tokens, "email") && !hasAnyToken(tokens, "domain", "template", "subject", "provider", "host")))
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "邮箱", "电子邮件", "email address")
	noteHit := containsAnyPhrase(businessNote, "邮箱", "电子邮件", "邮件地址", "email", "e-mail")
	tagHit := hasAnyTag(tags, "email", "mail", "邮箱")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchPhoneWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && (hasAnyExact(joined, "phone", "phone_number", "phone_no", "mobile", "mobile_number", "mobile_no", "cellphone", "cell_phone", "tel", "telephone", "contact_phone") ||
		(hasAnyToken(tokens, "phone", "mobile", "cellphone", "telephone") && !hasAnyToken(tokens, "code", "prefix", "country", "brand", "os")))
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "手机号", "联系电话", "移动电话", "phone number", "mobile number")
	noteHit := matchPhoneBusinessNote(businessNote)
	tagHit := hasAnyTag(tags, "phone", "mobile", "tel", "手机号", "手机", "电话")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchPhoneByAnnotations(businessNote string, tags []string) (string, bool) {
	noteHit := matchPhoneBusinessNote(businessNote)
	tagHit := hasAnyTag(tags, "phone", "mobile", "tel", "手机号", "手机", "电话")
	return resolveMatchSource(false, false, noteHit, tagHit)
}

var phoneNoteNonNumberContextWords = []string{
	"os", "brand", "model", "device", "app", "client", "platform",
	"web", "sdk", "version", "type", "prefix", "country", "code", "carrier",
}

func matchPhoneBusinessNote(businessNote string) bool {
	if businessNote == "" {
		return false
	}
	if containsAnyPhrase(businessNote,
		"手机号", "联系电话", "移动电话", "电话号码", "手机号码",
		"phone number", "mobile number", "telephone number", "cellphone", "cell phone",
		"phone_number", "mobile_number", "phone_no", "mobile_no",
	) {
		return true
	}
	if strings.Contains(businessNote, "手机") && !containsAnyPhrase(businessNote, "手机型号", "手机系统", "手机品牌", "手机设备", "手机端", "手机版本", "手机操作系统") {
		return true
	}
	words := splitProseWords(businessNote)
	if hasAnyToken(words, "telephone") {
		return true
	}
	if hasAnyToken(words, "phone", "mobile") && !hasAnyToken(words, phoneNoteNonNumberContextWords...) {
		return true
	}
	return false
}

func matchAddressWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && (hasAnyExact(joined, "address", "home_address", "street_address", "mailing_address", "shipping_address", "billing_address", "residential_address", "street", "postal_code", "zip_code") ||
		(hasAnyToken(tokens, "address") && !hasAnyToken(tokens, "ip", "mac", "email", "url", "uri", "wallet", "remote", "server", "host", "bind", "listen", "endpoint")))
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "家庭住址", "收货地址", "通讯地址")
	noteHit := containsAnyPhrase(businessNote, "家庭住址", "收货地址", "通讯地址", "居住地址", "详细地址", "home address", "shipping address", "street address")
	tagHit := hasAnyTag(tags, "address", "住址", "地址")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchPersonNameWithSource(nameSuppressed bool, joined string, tokens, tableTokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && (hasAnyExact(joined, "full_name", "real_name", "realname", "legal_name", "first_name", "last_name", "given_name", "family_name", "surname", "middle_name", "legal_person") ||
		(joined == "name" && hasAnyToken(tableTokens, "user", "users", "member", "members", "customer", "customers", "employee", "employees", "person", "persons", "patient", "patients", "contact", "contacts", "profile", "profiles", "account", "accounts")))
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "真实姓名", "用户姓名", "法定代表人")
	noteHit := containsAnyPhrase(businessNote, "真实姓名", "用户姓名", "客户姓名", "法定代表人", "real name", "full name")
	tagHit := hasAnyTag(tags, "person_name", "real_name", "姓名")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchAuthIdentifierWithSource(nameSuppressed bool, joined string, tokens []string, comment, businessNote string, tags []string) (string, bool) {
	nameHit := !nameSuppressed && (hasAnyExact(joined, "openid", "open_id", "unionid", "union_id", "external_sub", "oidc_sub", "saml_name_id", "subject_id", "sso_id", "auth_id") ||
		hasAnyToken(tokens, "openid", "unionid"))
	commentHit := !nameSuppressed && containsAnyPhrase(comment, "openid", "unionid", "单点登录标识")
	noteHit := containsAnyPhrase(businessNote, "openid", "unionid", "单点登录标识", "sso id")
	tagHit := hasAnyTag(tags, "openid", "unionid", "auth_id", "sso")
	return resolveMatchSource(nameHit, commentHit, noteHit, tagHit)
}

func matchGenericPIIAnnotation(businessNote string, tags []string) (string, bool) {
	noteHit := matchGenericPIINote(businessNote)
	tagHit := hasAnyTag(tags, "pii", "sensitive", "privacy", "confidential", "敏感", "敏感字段", "隐私", "个人隐私", "个人信息")
	return resolveMatchSource(false, false, noteHit, tagHit)
}

func matchGenericPIINote(businessNote string) bool {
	if businessNote == "" {
		return false
	}
	for _, phrase := range []string{"个人敏感", "敏感信息", "个人隐私", "隐私数据"} {
		if containsNonNegatedCJKPhrase(businessNote, phrase) {
			return true
		}
	}
	return containsNonNegatedASCIIWord(businessNote, "pii")
}

func containsNonNegatedCJKPhrase(text, phrase string) bool {
	negPrefixes := []string{"非", "不含", "不包含", "无"}
	offset := 0
	for {
		idx := strings.Index(text[offset:], phrase)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		before := strings.TrimRight(text[:abs], " \t-_:：/()（）")
		negated := false
		for _, neg := range negPrefixes {
			if strings.HasSuffix(before, neg) {
				negated = true
				break
			}
		}
		if !negated {
			return true
		}
		offset = abs + len(phrase)
	}
}

func containsNonNegatedASCIIWord(text, target string) bool {
	words := splitProseWords(text)
	for i, w := range words {
		if w != target {
			continue
		}
		if i > 0 {
			prev := words[i-1]
			if prev == "non" || prev == "not" || prev == "no" || prev == "without" ||
				strings.HasSuffix(prev, "非") || strings.HasSuffix(prev, "不含") || strings.HasSuffix(prev, "不包含") || strings.HasSuffix(prev, "无") {
				continue
			}
			if prev == "a" && i > 1 && words[i-2] == "not" {
				continue
			}
		}
		return true
	}
	return false
}

func splitProseWords(text string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur = append(cur, unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return out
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

func isUUIDType(dt string) bool {
	return dt == "uuid" || strings.HasPrefix(dt, "uuid(") || dt == "uniqueidentifier"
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
