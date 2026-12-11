package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestCollectHost_DefaultsIncompleteAndPureGoReadOnlyFacts(t *testing.T) {
	tmp := t.TempDir()
	osRelease := filepath.Join(tmp, "os-release")
	if err := os.WriteFile(osRelease, []byte("NAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nPRETTY_NAME=\"Ubuntu 24.04.1 LTS\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	machineID := filepath.Join(tmp, "machine-id")
	rawMachineID := "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(machineID, []byte(rawMachineID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		gotScanResult string
		gotRows       []service.IngestionRow
		confirmCalled bool
	)
	chSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(f)
		f.Close()
		rows, err := service.ParseIngestion(r.FormValue("format"), raw)
		if err != nil {
			t.Errorf("ParseIngestion: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := service.ValidateIngestionRows(rows); err != nil {
			t.Errorf("ValidateIngestionRows: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotRows = rows
		preview := service.PreviewIngestion(rows, nil)
		if r.URL.Path == "/admin/ingestions/confirm" {
			confirmCalled = true
			gotScanResult = r.FormValue("collectorScanResult")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(preview)
	}))
	defer chSrv.Close()

	var out bytes.Buffer
	summary, err := RunCollectHost(context.Background(), CollectHostConfig{
		ServerURL:   chSrv.URL,
		Token:       "chmp_host.secret",
		Environment: "3",
		AutoConfirm: true,
		Now:         func() time.Time { return time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC) },
		hostnameFn:  func() (string, error) { return "app-vm-01.prod.internal", nil },
		interfacesFn: func() ([]net.Interface, error) {
			return []net.Interface{
				{Name: "lo0", Flags: net.FlagUp | net.FlagLoopback},
				{Name: "eth0", Flags: net.FlagUp},
			}, nil
		},
		ifaceAddrsFn: func(i net.Interface) ([]net.Addr, error) {
			if i.Name == "lo0" {
				return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)}}, nil
			}
			return []net.Addr{
				&net.IPNet{IP: net.ParseIP("169.254.10.20"), Mask: net.CIDRMask(16, 32)},
				&net.IPNet{IP: net.ParseIP("10.42.8.15"), Mask: net.CIDRMask(24, 32)},
			}, nil
		},
		osReleasePath: osRelease,
		machineIDPath: machineID,
	}, &out)
	if err != nil {
		t.Fatalf("RunCollectHost failed: %v", err)
	}
	if !confirmCalled || gotScanResult != string(model.CollectorScanResultIncomplete) {
		t.Fatalf("expected confirm with default incomplete scanResult, got called=%v scanResult=%q", confirmCalled, gotScanResult)
	}
	if summary.Discovered != 1 || len(gotRows) != 1 {
		t.Fatalf("expected 1 host row, got %+v", summary)
	}
	row := gotRows[0]
	if row.CIType != model.ResourceTypeHost || row.Profile["hostname"] != "app-vm-01.prod.internal" ||
		row.Profile["ipAddress"] != "10.42.8.15" || row.Profile["osName"] != "Ubuntu 24.04.1 LTS" {
		t.Fatalf("unexpected host row profile: %+v", row.Profile)
	}
	// Must NEVER transmit raw machine-id plaintext.
	for _, ext := range row.ExternalIdentifiers {
		if strings.Contains(ext.Value, rawMachineID) {
			t.Fatalf("host collector leaked raw machine-id: %+v", ext)
		}
	}
}

func TestCollectHost_RefusesSymlinkOSReleaseAndSupportsOfflineDryRun(t *testing.T) {
	tmp := t.TempDir()
	secretTarget := filepath.Join(tmp, "secret-target")
	if err := os.WriteFile(secretTarget, []byte("PRETTY_NAME=\"SENSITIVE\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(tmp, "os-release-link")
	if err := os.Symlink(secretTarget, symlinkPath); err != nil {
		t.Fatal(err)
	}

	summary, err := RunCollectHost(context.Background(), CollectHostConfig{
		DryRun:        true,
		Environment:   "1",
		hostnameFn:    func() (string, error) { return "dev-laptop", nil },
		interfacesFn:  func() ([]net.Interface, error) { return nil, nil },
		osReleasePath: symlinkPath,
		machineIDPath: filepath.Join(tmp, "nonexistent-machine-id"),
	}, io.Discard)
	if err != nil {
		t.Fatalf("offline dry-run failed: %v", err)
	}
	if summary.Confirmed || summary.Previewed || summary.Discovered != 1 {
		t.Fatalf("unexpected offline dry-run summary: %+v", summary)
	}
	gotOS := summary.Rows[0].Profile["osName"]
	wantFallback := runtime.GOOS + "/" + runtime.GOARCH
	if gotOS != wantFallback {
		t.Fatalf("symlink os-release must be refused and fall back to %q, got %q", wantFallback, gotOS)
	}
}

func TestParseCollectHostFlags_DefaultsIncomplete(t *testing.T) {
	cfg, err := ParseCollectHostFlags(
		[]string{"--environment", "staging"},
		func(k string) string {
			if k == DefaultCollectorTokenEnv {
				return "chmp_test.secret"
			}
			return ""
		},
		io.Discard,
	)
	if err != nil {
		t.Fatalf("ParseCollectHostFlags: %v", err)
	}
	if cfg.ScanResult != model.CollectorScanResultIncomplete {
		t.Fatalf("default ScanResult = %q, want incomplete", cfg.ScanResult)
	}
}
