// Package consolebff implements the Go-embedded Console BFF boundary and
// static SPA host for the ControlHub browser console.
package consolebff

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Config holds the validated Operator Session BFF configuration.
type Config struct {
	// ActiveKey is the 32-byte AES-256-GCM sealing key.
	ActiveKey []byte
	// PreviousKey is the optional prior 32-byte key accepted during the
	// fixed 15-minute rotation window.
	PreviousKey []byte
	// ConsoleOrigin is the single normalized HTTP(S) web origin permitted
	// to send state-changing Console BFF requests.
	ConsoleOrigin string
	// SecureCookies controls the Secure attribute on Operator Session cookies.
	// Production (CONTROLHUB_ENVIRONMENT != "nonproduction") never allows false.
	SecureCookies bool
}

var base64Key32Pattern = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)

// LoadConfigFromEnv loads and validates the BFF configuration from the process
// environment.
func LoadConfigFromEnv() (Config, error) {
	return LoadConfig(os.Getenv)
}

// LoadConfig loads and validates the Operator Session BFF configuration using
// the provided lookup function. Errors are fail-closed and contain only safe
// problem codes — never key material, origins, or credentials.
func LoadConfig(getenv func(string) string) (Config, error) {
	var problems []string

	activeKey, ok := decodeKeyMaterial(getenv("CONTROLHUB_BFF_SESSION_KEY"))
	if !ok {
		problems = append(problems, "invalid-or-missing-active-key")
	}

	var previousKey []byte
	if rawPrev := strings.TrimSpace(getenv("CONTROLHUB_BFF_PREVIOUS_SESSION_KEY")); rawPrev != "" {
		decodedPrev, prevOK := decodeKeyMaterial(rawPrev)
		if !prevOK {
			problems = append(problems, "invalid-previous-key")
		} else if ok && bytes.Equal(decodedPrev, activeKey) {
			problems = append(problems, "previous-key-equals-active-key")
		} else {
			previousKey = decodedPrev
		}
	}

	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"

	consoleOrigin, originOK := normalizeConsoleOrigin(getenv("CONTROLHUB_BFF_CONSOLE_ORIGIN"), isProduction)
	if !originOK {
		problems = append(problems, "invalid-or-missing-console-origin")
	}

	rawSecure := strings.TrimSpace(getenv("CONTROLHUB_BFF_SECURE_COOKIES"))
	secureCookies := true
	switch rawSecure {
	case "", "true":
		secureCookies = true
	case "false":
		secureCookies = false
	default:
		problems = append(problems, "invalid-secure-cookie-policy")
	}
	if !secureCookies && isProduction {
		problems = append(problems, "insecure-cookies-in-production")
	}

	if len(problems) > 0 {
		return Config{}, errors.New("invalid console BFF configuration: " + strings.Join(problems, ", "))
	}

	return Config{
		ActiveKey:     activeKey,
		PreviousKey:   previousKey,
		ConsoleOrigin: consoleOrigin,
		SecureCookies: secureCookies,
	}, nil
}

// hasRepeatingPattern rejects key material whose content repeats at periods
// 1, 2, 4, 8, or 16 bytes. This is a structural diversity guard, not an
// entropy proof.
func hasRepeatingPattern(buf []byte) bool {
	for period := 1; period <= 16; period *= 2 {
		if len(buf)%period != 0 {
			continue
		}
		prefix := buf[:period]
		matches := true
		for i := period; i < len(buf); i += period {
			if !bytes.Equal(buf[i:i+period], prefix) {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func decodeKeyMaterial(raw string) ([]byte, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, false
	}
	if !base64Key32Pattern.MatchString(value) {
		return nil, false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != 32 {
		return nil, false
	}
	if hasRepeatingPattern(decoded) {
		return nil, false
	}
	return decoded, true
}

func normalizeConsoleOrigin(raw string, isProduction bool) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", false
	}
	if strings.ContainsAny(value, " \t\r\n,#?") {
		return "", false
	}
	u, err := url.Parse(value)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return "", false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	if u.Path != "" && u.Path != "/" {
		return "", false
	}
	if isProduction && scheme != "https" {
		return "", false
	}

	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return scheme + "://" + host, true
}
