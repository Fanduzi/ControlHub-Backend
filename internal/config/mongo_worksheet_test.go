package config

import "testing"

func TestMongoWorksheetConfigRequiresAbsolutePath(t *testing.T) {
	for _, tc := range []struct {
		environment, path string
		valid             bool
	}{
		{"production", "", true},
		{"production", "/mongo/active.json", true},
		{"", "/mongo/active.json", true},
		{"production", "relative.json", false},
		{"nonproduction", "relative.json", false},
		{"nonproduction", "/mongo/active.json", true},
	} {
		t.Run(tc.environment+tc.path, func(t *testing.T) {
			t.Setenv("CONTROLHUB_ENVIRONMENT", tc.environment)
			t.Setenv("CONTROLHUB_CH_PREVIEW_DIR", "")
			t.Setenv("CONTROLHUB_REDIS_WORKSHEET_CONFIG", "")
			t.Setenv("CONTROLHUB_MONGO_WORKSHEET_CONFIG", tc.path)
			cfg, err := Load()
			if (err == nil) != tc.valid || (tc.valid && cfg.MongoWorksheetPath != tc.path) {
				t.Fatalf("path=%q err=%v", cfg.MongoWorksheetPath, err)
			}
		})
	}
}
