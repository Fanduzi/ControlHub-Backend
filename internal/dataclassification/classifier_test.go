package dataclassification

import "testing"

func TestClassifySensitiveColumnsAndNoiseSuppression(t *testing.T) {
	tests := []struct {
		name     string
		col      ColumnMetadata
		wantHit  bool
		wantRule string
		wantCred bool
	}{
		{
			name:     "email column on users",
			col:      ColumnMetadata{TableName: "users", ColumnName: "email", DataType: "varchar(255)"},
			wantHit:  true,
			wantRule: RulePIIEmail,
		},
		{
			name:     "camelCase mobile phone",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "mobileNumber", DataType: "character varying(32)"},
			wantHit:  true,
			wantRule: RulePIIPhone,
		},
		{
			name:     "national id card",
			col:      ColumnMetadata{TableName: "kyc_profiles", ColumnName: "national_id_number", DataType: "varchar(64)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "bank card / iban",
			col:      ColumnMetadata{TableName: "payouts", ColumnName: "iban", DataType: "text"},
			wantHit:  true,
			wantRule: RuleFinancial,
		},
		{
			name:     "real name vs table name",
			col:      ColumnMetadata{TableName: "employees", ColumnName: "name", DataType: "varchar(128)"},
			wantHit:  true,
			wantRule: RulePIIPersonName,
		},
		{
			name:     "shipping address",
			col:      ColumnMetadata{TableName: "orders", ColumnName: "shipping_address", DataType: "varchar(512)"},
			wantHit:  true,
			wantRule: RulePIIAddress,
		},
		{
			name:    "ip_address excluded from pii_address",
			col:     ColumnMetadata{TableName: "audit_events", ColumnName: "ip_address", DataType: "varchar(64)"},
			wantHit: false,
		},
		{
			name:     "password hash triggers credential_secret",
			col:      ColumnMetadata{TableName: "users", ColumnName: "password_hash", DataType: "text"},
			wantHit:  true,
			wantRule: RuleCredential,
			wantCred: true,
		},
		{
			name:     "api token triggers credential_secret",
			col:      ColumnMetadata{TableName: "integrations", ColumnName: "api_secret", DataType: "text"},
			wantHit:  true,
			wantRule: RuleCredential,
			wantCred: true,
		},
		{
			name:     "sso openid triggers auth_identifier",
			col:      ColumnMetadata{TableName: "user_identities", ColumnName: "openid", DataType: "varchar(128)"},
			wantHit:  true,
			wantRule: RuleAuthIdentifier,
		},
		{
			name:    "timestamp and boolean noise suppressed",
			col:     ColumnMetadata{TableName: "users", ColumnName: "email_verified_at", DataType: "timestamp"},
			wantHit: false,
		},
		{
			name:    "boolean phone flag suppressed",
			col:     ColumnMetadata{TableName: "users", ColumnName: "has_phone", DataType: "boolean"},
			wantHit: false,
		},
		{
			name:    "generic created_by / status suppressed",
			col:     ColumnMetadata{TableName: "orders", ColumnName: "created_by", DataType: "bigint"},
			wantHit: false,
		},
		{
			name:     "id_card_no detected as national ID",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "id_card_no", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "id_card_number detected as national ID",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "id_card_number", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "id_card_num not suppressed by _num suffix",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "id_card_num", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "identity_card_no detected as national ID",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "identity_card_no", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "identity_card_number detected as national ID",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "identity_card_number", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "id_no detected as national ID",
			col:      ColumnMetadata{TableName: "customers", ColumnName: "id_no", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "driver_license_no detected as national ID",
			col:      ColumnMetadata{TableName: "drivers", ColumnName: "driver_license_no", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "driver_license_number detected as national ID",
			col:      ColumnMetadata{TableName: "drivers", ColumnName: "driver_license_number", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "prefixed user_id_card_front detected via id_card substring",
			col:      ColumnMetadata{TableName: "kyc_docs", ColumnName: "user_id_card_front", DataType: "varchar(64)"},
			wantHit:  true,
			wantRule: RulePIINationalID,
		},
		{
			name:     "phone_num not suppressed by _num suffix",
			col:      ColumnMetadata{TableName: "users", ColumnName: "phone_num", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIIPhone,
		},
		{
			name:     "mobile_num not suppressed by _num suffix",
			col:      ColumnMetadata{TableName: "users", ColumnName: "mobile_num", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RulePIIPhone,
		},
		{
			name:     "bank_card_num not suppressed by _num suffix",
			col:      ColumnMetadata{TableName: "payouts", ColumnName: "bank_card_num", DataType: "varchar(32)"},
			wantHit:  true,
			wantRule: RuleFinancial,
		},
		{
			name:    "card_id does not false positive",
			col:     ColumnMetadata{TableName: "payments", ColumnName: "card_id", DataType: "bigint"},
			wantHit: false,
		},
		{
			name:    "credit_card_id does not false positive",
			col:     ColumnMetadata{TableName: "payments", ColumnName: "credit_card_id", DataType: "bigint"},
			wantHit: false,
		},
		{
			name:    "prepaid_card_id does not false positive",
			col:     ColumnMetadata{TableName: "payments", ColumnName: "prepaid_card_id", DataType: "bigint"},
			wantHit: false,
		},
		{
			name:    "order_id does not false positive",
			col:     ColumnMetadata{TableName: "orders", ColumnName: "order_id", DataType: "bigint"},
			wantHit: false,
		},
		{
			name:    "retry_num still suppressed by _num suffix",
			col:     ColumnMetadata{TableName: "jobs", ColumnName: "retry_num", DataType: "int"},
			wantHit: false,
		},
		{
			name:    "email_num still suppressed by _num suffix",
			col:     ColumnMetadata{TableName: "stats", ColumnName: "email_num", DataType: "int"},
			wantHit: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Classify(tc.col)
			if ok != tc.wantHit {
				t.Fatalf("Classify(%+v) ok=%v, want %v (got=%+v)", tc.col, ok, tc.wantHit, got)
			}
			if !ok {
				return
			}
			if got.RuleID != tc.wantRule {
				t.Fatalf("RuleID = %q, want %q", got.RuleID, tc.wantRule)
			}
			if got.CredentialRisk != tc.wantCred {
				t.Fatalf("CredentialRisk = %v, want %v", got.CredentialRisk, tc.wantCred)
			}
		})
	}
}

func TestClassifyWithDataDictionaryNotesAndTags(t *testing.T) {
	tests := []struct {
		name       string
		col        ColumnMetadata
		wantHit    bool
		wantRule   string
		wantSource string
		wantCred   bool
	}{
		{
			name: "cryptic column ext_1 annotated with Chinese mobile phone businessNote",
			col: ColumnMetadata{
				TableName:    "member_ext",
				ColumnName:   "ext_1",
				DataType:     "varchar(64)",
				BusinessNote: "用户手机号（下单联系方式）",
			},
			wantHit:    true,
			wantRule:   RulePIIPhone,
			wantSource: MatchSourceBusinessNote,
		},
		{
			name: "cryptic column c_val annotated with Chinese national ID businessNote",
			col: ColumnMetadata{
				TableName:    "member_ext",
				ColumnName:   "c_val",
				DataType:     "varchar(64)",
				BusinessNote: "实名认证身份证号",
			},
			wantHit:    true,
			wantRule:   RulePIINationalID,
			wantSource: MatchSourceBusinessNote,
		},
		{
			name: "cryptic column attr_02 annotated with Chinese bank card businessNote",
			col: ColumnMetadata{
				TableName:    "settlements",
				ColumnName:   "attr_02",
				DataType:     "varchar(64)",
				BusinessNote: "结算银行卡号",
			},
			wantHit:    true,
			wantRule:   RuleFinancial,
			wantSource: MatchSourceBusinessNote,
		},
		{
			name: "cryptic column ext_3 annotated with PII tag only",
			col: ColumnMetadata{
				TableName:  "member_ext",
				ColumnName: "ext_3",
				DataType:   "varchar(128)",
				Tags:       []string{"PII", "customer-profile"},
			},
			wantHit:    true,
			wantRule:   RulePIITagged,
			wantSource: MatchSourceTag,
		},
		{
			name: "cryptic column ext_4 annotated with secret tag triggers credential_secret",
			col: ColumnMetadata{
				TableName:  "integrations",
				ColumnName: "ext_4",
				DataType:   "text",
				Tags:       []string{"secret"},
			},
			wantHit:    true,
			wantRule:   RuleCredential,
			wantSource: MatchSourceTag,
			wantCred:   true,
		},
		{
			name: "SQL comment match reports column_comment source",
			col: ColumnMetadata{
				TableName:  "customers",
				ColumnName: "contact_ref",
				DataType:   "varchar(128)",
				Comment:    "Primary customer email address",
			},
			wantHit:    true,
			wantRule:   RulePIIEmail,
			wantSource: MatchSourceColumnComment,
		},
		{
			name: "cryptic column without note or tag remains non-sensitive",
			col: ColumnMetadata{
				TableName:    "member_ext",
				ColumnName:   "ext_1",
				DataType:     "varchar(64)",
				BusinessNote: "业务拓展字段（订单渠道编码）",
				Tags:         []string{"analytics"},
			},
			wantHit: false,
		},
		{
			name: "temporal column stays suppressed even with PII tag",
			col: ColumnMetadata{
				TableName:    "member_ext",
				ColumnName:   "updated_at",
				DataType:     "timestamp",
				BusinessNote: "用户手机号更新时间",
				Tags:         []string{"PII"},
			},
			wantHit: false,
		},
		{
			name: "boolean column stays suppressed even with PII tag",
			col: ColumnMetadata{
				TableName:    "member_ext",
				ColumnName:   "marketing_opt_in",
				DataType:     "boolean",
				BusinessNote: "Customer PII consent flag",
				Tags:         []string{"PII"},
			},
			wantHit: false,
		},
		{
			name: "mobile OS prose does NOT false-positive as phone",
			col: ColumnMetadata{
				TableName:    "devices",
				ColumnName:   "ext_os",
				DataType:     "varchar(64)",
				BusinessNote: "mobile OS version collected by telemetry",
			},
			wantHit: false,
		},
		{
			name: "non-PII and not pii prose do NOT match generic PII",
			col: ColumnMetadata{
				TableName:    "analytics",
				ColumnName:   "ext_bucket",
				DataType:     "varchar(64)",
				BusinessNote: "non-PII marketing cohort (not pii, no PII stored)",
			},
			wantHit: false,
		},
		{
			name: "explicit PII tag still matches even when prose says non-PII",
			col: ColumnMetadata{
				TableName:    "member_ext",
				ColumnName:   "ext_tagged",
				DataType:     "varchar(64)",
				BusinessNote: "legacy note said non-PII",
				Tags:         []string{"PII"},
			},
			wantHit:    true,
			wantRule:   RulePIITagged,
			wantSource: MatchSourceTag,
		},
		{
			name: "PostgreSQL uuid column explicitly tagged PII matches",
			col: ColumnMetadata{
				TableName:  "accounts",
				ColumnName: "external_ref",
				DataType:   "uuid",
				Tags:       []string{"PII"},
			},
			wantHit:    true,
			wantRule:   RulePIITagged,
			wantSource: MatchSourceTag,
		},
		{
			name: "PostgreSQL uuid column without PII tag remains non-sensitive",
			col: ColumnMetadata{
				TableName:  "accounts",
				ColumnName: "account_uuid",
				DataType:   "uuid",
			},
			wantHit: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Classify(tc.col)
			if ok != tc.wantHit {
				t.Fatalf("Classify(%+v) ok=%v, want %v (got=%+v)", tc.col, ok, tc.wantHit, got)
			}
			if !ok {
				return
			}
			if got.RuleID != tc.wantRule {
				t.Fatalf("RuleID = %q, want %q", got.RuleID, tc.wantRule)
			}
			if got.MatchSource != tc.wantSource {
				t.Fatalf("MatchSource = %q, want %q", got.MatchSource, tc.wantSource)
			}
			if got.CredentialRisk != tc.wantCred {
				t.Fatalf("CredentialRisk = %v, want %v", got.CredentialRisk, tc.wantCred)
			}
		})
	}
}
