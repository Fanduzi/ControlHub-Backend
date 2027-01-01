package version

import "testing"

func TestVersionFormatting(t *testing.T) {
	orig := Version
	defer func() {
		Version = orig
	}()

	if Bare() == "" || Bare() == "dev" {
		t.Fatalf("default Bare() = %q, want non-empty release semver", Bare())
	}
	if Tag() != "v"+Bare() {
		t.Fatalf("default Tag() = %q, want %q", Tag(), "v"+Bare())
	}

	cases := []struct {
		name      string
		raw       string
		wantBare  string
		wantTag   string
		wantAgent string
	}{
		{
			name:      "bare semver",
			raw:       "2.3.4",
			wantBare:  "2.3.4",
			wantTag:   "v2.3.4",
			wantAgent: "ControlHub-Webhook/2.3.4",
		},
		{
			name:      "v-prefixed tag",
			raw:       "v2.3.4",
			wantBare:  "2.3.4",
			wantTag:   "v2.3.4",
			wantAgent: "ControlHub-Webhook/2.3.4",
		},
		{
			name:      "trimmed v-prefixed tag",
			raw:       "  v2.0.0-rc1  ",
			wantBare:  "2.0.0-rc1",
			wantTag:   "v2.0.0-rc1",
			wantAgent: "ControlHub-Webhook/2.0.0-rc1",
		},
		{
			name:      "dev build",
			raw:       "dev",
			wantBare:  "dev",
			wantTag:   "dev",
			wantAgent: "ControlHub-Webhook/dev",
		},
		{
			name:      "empty string falls back to dev",
			raw:       "",
			wantBare:  "dev",
			wantTag:   "dev",
			wantAgent: "ControlHub-Webhook/dev",
		},
		{
			name:      "whitespace and bare v falls back to dev",
			raw:       "  v  ",
			wantBare:  "dev",
			wantTag:   "dev",
			wantAgent: "ControlHub-Webhook/dev",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			Version = tc.raw
			if got := Bare(); got != tc.wantBare {
				t.Fatalf("Bare() = %q, want %q", got, tc.wantBare)
			}
			if got := Tag(); got != tc.wantTag {
				t.Fatalf("Tag() = %q, want %q", got, tc.wantTag)
			}
			if got := UserAgent("ControlHub-Webhook"); got != tc.wantAgent {
				t.Fatalf("UserAgent() = %q, want %q", got, tc.wantAgent)
			}
		})
	}
}
