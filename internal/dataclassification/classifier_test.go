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
			name:     "ip_address excluded from pii_address",
			col:      ColumnMetadata{TableName: "audit_events", ColumnName: "ip_address", DataType: "varchar(64)"},
			wantHit:  false,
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
			name:     "timestamp and boolean noise suppressed",
			col:      ColumnMetadata{TableName: "users", ColumnName: "email_verified_at", DataType: "timestamp"},
			wantHit:  false,
		},
		{
			name:     "boolean phone flag suppressed",
			col:      ColumnMetadata{TableName: "users", ColumnName: "has_phone", DataType: "boolean"},
			wantHit:  false,
		},
		{
			name:     "generic created_by / status suppressed",
			col:      ColumnMetadata{TableName: "orders", ColumnName: "created_by", DataType: "bigint"},
			wantHit:  false,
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
