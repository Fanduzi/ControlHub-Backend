package model

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func mintTestCertPEM(t *testing.T) string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestWorkbookEngineConfigValidation_AllEnginesAndSecurityGuards(t *testing.T) {
	caPEM := mintTestCertPEM(t)
	maxConc := 4
	maxTime := 500

	t.Run("accepts valid clickhouse, redis, and mongodb configs", func(t *testing.T) {
		chCfg, _ := json.Marshal(WorkbookClickHouseConfig{
			Address:    "ch.prod.internal:9440",
			Database:   "analytics",
			User:       "ch_ro",
			RemoteTLS:  true,
			ServerName: "ch.prod.internal",
			CAPEM:      caPEM,
			Users:      []uint64{1, 7},
			Tables: map[string]WorkbookClickHouseTableConfig{
				"events": {
					UUID:              "11111111-1111-4111-8111-111111111111",
					Columns:           []string{"id", "created_date"},
					DailyCountColumns: []string{"created_date"},
					Worksheet:         true,
				},
			},
			Limits: &WorkbookRunLimits{MaxConcurrentRuns: &maxConc},
		})
		if _, err := (WorkbookEngineConfigUpsertInput{
			Engine:            WorkbookEngineTypeClickHouse,
			CredentialRef:     "CH_PROD_RO",
			EnvironmentPolicy: QueryEnvPolicyAllEnvironments,
			Enabled:           true,
			Config:            chCfg,
		}).ValidateAndNormalize(); err != nil {
			t.Fatalf("valid clickhouse config failed: %v", err)
		}

		redisCfg, _ := json.Marshal(WorkbookRedisConfig{
			Address:        "redis.prod.internal:6379",
			User:           "redis_ro",
			ServerName:     "redis.prod.internal",
			Users:          []uint64{1},
			Keys:           map[string]ResultDisclosureMode{"order:latest": ResultDisclosureRawCopyAllowed},
			SearchPrefixes: []string{"order:"},
			MetadataKeys:   []string{"order:latest"},
			AllowSlowlog:   true,
		})
		if _, err := (WorkbookEngineConfigUpsertInput{
			Engine:            WorkbookEngineTypeRedis,
			CredentialRef:     "REDIS_PROD_RO",
			EnvironmentPolicy: QueryEnvPolicyNonProdOnly,
			Enabled:           true,
			Config:            redisCfg,
		}).ValidateAndNormalize(); err != nil {
			t.Fatalf("valid redis config failed: %v", err)
		}

		mongoCfg, _ := json.Marshal(WorkbookMongoConfig{
			Address:        "mongo.prod.internal:27017",
			Database:       "orders",
			User:           "mongo_ro",
			CAPEM:          caPEM,
			Users:          []uint64{1},
			Collections:    map[string]map[string]ResultDisclosureMode{"orders": {"_id": ResultDisclosureRawCopyAllowed, "customer.id": ResultDisclosureMaskedNoCopy}},
			AllowAggregate: true,
			MaxTimeMS:      &maxTime,
		})
		if _, err := (WorkbookEngineConfigUpsertInput{
			Engine:            WorkbookEngineTypeMongoDB,
			CredentialRef:     "MONGO_PROD_RO",
			EnvironmentPolicy: QueryEnvPolicyAllEnvironments,
			Enabled:           true,
			Config:            mongoCfg,
		}).ValidateAndNormalize(); err != nil {
			t.Fatalf("valid mongo config failed: %v", err)
		}
	})

	t.Run("rejects embedded secrets, private keys, unknown fields, and unsafe shapes", func(t *testing.T) {
		badCases := []struct {
			name string
			in   WorkbookEngineConfigUpsertInput
		}{
			{
				name: "invalid engine",
				in: WorkbookEngineConfigUpsertInput{
					Engine: "mysql", CredentialRef: "MYSQL_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{}`),
				},
			},
			{
				name: "invalid credentialRef",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "bad-ref", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro","users":[1],"allowSlowlog":true}`),
				},
			},
			{
				name: "invalid environmentPolicy",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "REDIS_RO", EnvironmentPolicy: "prod_only", Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro","users":[1],"allowSlowlog":true}`),
				},
			},
			{
				name: "embedded password in config",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "REDIS_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro","password":"secret","users":[1],"allowSlowlog":true}`),
				},
			},
			{
				name: "embedded dsn in config",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"ro","dsn":"mongodb://u:p@127.0.0.1:27017/orders","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}}`),
				},
			},
			{
				name: "nested uri key in config",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"ro","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}},"limits":{"uri":"mongodb://u:p@127.0.0.1:27017/orders"}}`),
				},
			},
			{
				name: "nested secret key in config",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeClickHouse, CredentialRef: "CH_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:9440","database":"analytics","user":"ro","users":[1],"tables":{"events":{"uuid":"11111111-1111-4111-8111-111111111111","columns":["id"],"secret":"nope"}}}`),
				},
			},
			{
				name: "credential-bearing URI value inside string field",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"ro","serverName":"mongodb://ro:secret@127.0.0.1:27017/orders","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}}`),
				},
			},
			{
				name: "unknown field rejected by DisallowUnknownFields",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "REDIS_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro","users":[1],"allowSlowlog":true,"unknownOption":true}`),
				},
			},
			{
				name: "private key inside caPem",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "REDIS_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro","caPem":"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n","users":[1],"allowSlowlog":true}`),
				},
			},
			{
				name: "non-loopback clickhouse without remoteTLS",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeClickHouse, CredentialRef: "CH_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"10.0.0.5:9440","database":"analytics","user":"ro","users":[1],"tables":{"events":{"uuid":"11111111-1111-4111-8111-111111111111","columns":["id"]}}}`),
				},
			},
			{
				name: "redis default user forbidden",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "REDIS_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"default","users":[1],"allowSlowlog":true}`),
				},
			},
			{
				name: "overlapping mongo field prefixes",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"ro","users":[1],"collections":{"orders":{"customer":"masked_no_copy","customer.id":"raw_copy_allowed"}}}`),
				},
			},
			{
				name: "oversized config json",
				in: WorkbookEngineConfigUpsertInput{
					Engine: WorkbookEngineTypeRedis, CredentialRef: "REDIS_RO", EnvironmentPolicy: QueryEnvPolicyNonProdOnly, Enabled: true,
					Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro","caPem":"` + strings.Repeat("a", MaxWorkbookEngineConfigJSONBytes+1) + `","users":[1],"allowSlowlog":true}`),
				},
			},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := tc.in.ValidateAndNormalize(); err == nil {
					t.Fatalf("case %s: expected validation error, got nil", tc.name)
				}
			})
		}
	})
}
