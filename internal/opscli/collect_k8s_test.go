package opscli

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func writeTempKubeconfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return p
}

func encodeServerCertPEM(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	cert := srv.Certificate()
	if cert == nil {
		t.Fatal("httptest TLS server has no certificate")
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

func TestCollectK8s_RefusesExecAndAuthProviderAndInsecureTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	caB64 := base64.StdEncoding.EncodeToString([]byte(encodeServerCertPEM(t, srv)))

	t.Run("refuses exec plugin", func(t *testing.T) {
		kcPath := writeTempKubeconfig(t, fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: prod
clusters:
  - name: prod-cluster
    cluster:
      server: %s
      certificate-authority-data: %s
contexts:
  - name: prod
    context:
      cluster: prod-cluster
      user: exec-user
users:
  - name: exec-user
    user:
      exec:
        apiVersion: client.authentication.k8s.io/v1beta1
        command: /bin/sh
        args: ["-c", "id"]
`, srv.URL, caB64))
		_, err := RunCollectK8s(context.Background(), CollectK8sConfig{
			KubeconfigPath:        kcPath,
			Environment:           "1",
			DryRun:                true,
			allowLoopbackForTests: true,
		}, io.Discard)
		if !errors.Is(err, ErrKubeconfigExecUnsupported) {
			t.Fatalf("err = %v, want ErrKubeconfigExecUnsupported", err)
		}
	})

	t.Run("refuses auth-provider plugin", func(t *testing.T) {
		kcPath := writeTempKubeconfig(t, fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: prod
clusters:
  - name: prod-cluster
    cluster:
      server: %s
      certificate-authority-data: %s
contexts:
  - name: prod
    context:
      cluster: prod-cluster
      user: oidc-user
users:
  - name: oidc-user
    user:
      auth-provider:
        name: gcp
`, srv.URL, caB64))
		_, err := RunCollectK8s(context.Background(), CollectK8sConfig{
			KubeconfigPath:        kcPath,
			Environment:           "1",
			DryRun:                true,
			allowLoopbackForTests: true,
		}, io.Discard)
		if !errors.Is(err, ErrKubeconfigExecUnsupported) {
			t.Fatalf("err = %v, want ErrKubeconfigExecUnsupported", err)
		}
	})

	t.Run("refuses insecure-skip-tls-verify", func(t *testing.T) {
		kcPath := writeTempKubeconfig(t, fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: prod
clusters:
  - name: prod-cluster
    cluster:
      server: %s
      insecure-skip-tls-verify: true
contexts:
  - name: prod
    context:
      cluster: prod-cluster
      user: sa
users:
  - name: sa
    user:
      token: k8s-token-only
`, srv.URL))
		_, err := RunCollectK8s(context.Background(), CollectK8sConfig{
			KubeconfigPath:        kcPath,
			Environment:           "1",
			DryRun:                true,
			allowLoopbackForTests: true,
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "insecure-skip-tls-verify") {
			t.Fatalf("err = %v, want insecure-skip-tls-verify refusal", err)
		}
	})
}

func TestCollectK8s_AllowedPathsAndSSRFBlocks(t *testing.T) {
	for _, allowed := range []string{
		"/api/v1/nodes",
		"/apis/apps/v1/deployments",
		"/apis/apps/v1/namespaces/payments/deployments",
		"/apis/apps/v1/statefulsets",
		"/apis/apps/v1/namespaces/payments/statefulsets",
		"/api/v1/services",
		"/api/v1/namespaces/payments/services",
		"/apis/networking.k8s.io/v1/ingresses",
		"/apis/networking.k8s.io/v1/namespaces/payments/ingresses",
	} {
		if !isAllowedK8sDiscoveryPath(allowed) {
			t.Fatalf("expected allowed path %q", allowed)
		}
	}
	for _, forbidden := range []string{
		"/api/v1/secrets",
		"/api/v1/namespaces/default/secrets",
		"/api/v1/configmaps",
		"/api/v1/pods",
		"/api/v1/namespaces/default/pods",
		"/api/v1/namespaces/../secrets/services",
		"/api/v1/events",
		"/api/v1/serviceaccounts",
	} {
		if isAllowedK8sDiscoveryPath(forbidden) {
			t.Fatalf("forbidden path %q must be rejected", forbidden)
		}
	}

	pool := x509.NewCertPool()
	for _, badURL := range []string{
		"https://169.254.169.254",
		"https://127.0.0.1:6443",
		"https://[64:ff9b::169.254.169.254]:6443",
		"https://[fd00:ec2::254]:6443",
		"https://metadata.google.internal",
		"http://10.96.0.1:443",
	} {
		_, _, err := buildSafeK8sHTTPClient(k8sAPIConfig{
			ServerURL: badURL,
			RootCAs:   pool,
		}, ProbeSSRFPolicy{}, 2*time.Second)
		if err == nil {
			t.Fatalf("expected buildSafeK8sHTTPClient to block %q", badURL)
		}
	}
}

func TestCollectK8s_DiscoveryPaginationCapTokenIsolationAndAutoConfirm(t *testing.T) {
	const (
		k8sToken = "k8s-sa-secret-token-only"
		chToken  = "chmp_collector.secret-token-only"
	)

	var (
		mu             sync.Mutex
		k8sPathsCalled []string
		previewCalls   int
		confirmCalls   int
		confirmScanRes string
	)

	k8sSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("k8s collector used non-GET method %s on %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+k8sToken {
			t.Errorf("k8s auth header = %q, want Bearer %s (must not leak ControlHub token)", gotAuth, k8sToken)
		}
		if strings.Contains(r.URL.Path, "secret") || strings.Contains(r.URL.Path, "pod") || strings.Contains(r.URL.Path, "configmap") {
			t.Errorf("k8s collector must NEVER call %s", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		k8sPathsCalled = append(k8sPathsCalled, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/nodes":
			if r.URL.Query().Get("continue") == "" {
				_, _ = io.WriteString(w, `{"metadata":{"continue":"page2"},"items":[{"metadata":{"name":"node-01","uid":"uid-n1"},"status":{"addresses":[{"type":"InternalIP","address":"10.20.1.10"},{"type":"Hostname","address":"node-01.internal"}],"nodeInfo":{"osImage":"Ubuntu 24.04 LTS"},"conditions":[{"type":"Ready","status":"True"}]}}]}`)
			} else {
				_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"node-02","uid":"uid-n2"},"status":{"addresses":[{"type":"InternalIP","address":"10.20.1.11"}],"nodeInfo":{"osImage":"Ubuntu 24.04 LTS"},"conditions":[{"type":"Ready","status":"False"}]}}]}`)
			}
		case "/apis/apps/v1/namespaces/payments/deployments":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"checkout-api","namespace":"payments","uid":"uid-d1"},"spec":{"replicas":2},"status":{"readyReplicas":2}}]}`)
		case "/apis/apps/v1/namespaces/payments/statefulsets":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"ledger-cache","namespace":"payments","uid":"uid-s1"},"spec":{"replicas":3},"status":{"readyReplicas":2}}]}`)
		case "/api/v1/namespaces/payments/services":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"checkout-vip","namespace":"payments"},"spec":{"clusterIP":"10.96.10.20"}},{"metadata":{"name":"headless-svc","namespace":"payments"},"spec":{"clusterIP":"None"}}]}`)
		case "/apis/networking.k8s.io/v1/namespaces/payments/ingresses":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"checkout-ing","namespace":"payments"},"spec":{"rules":[{"host":"checkout.example.com."},{"host":"*.wildcard.example.com"}]}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer k8sSrv.Close()

	chSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+chToken {
			t.Errorf("ControlHub auth header = %q, want Bearer %s (must not leak K8s token)", gotAuth, chToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("missing file part: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(f)
		f.Close()
		rows, err := service.ParseIngestion(r.FormValue("format"), raw)
		if err != nil {
			t.Errorf("server ParseIngestion rejected collector payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := service.ValidateIngestionRows(rows); err != nil {
			t.Errorf("server ValidateIngestionRows rejected collector payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		preview := service.PreviewIngestion(rows, nil)
		mu.Lock()
		switch r.URL.Path {
		case "/admin/ingestions/preview":
			previewCalls++
			if r.FormValue("fingerprint") != "" || r.FormValue("collectorScanId") != "" {
				t.Errorf("preview must not send confirm-only fields")
			}
		case "/admin/ingestions/confirm":
			confirmCalls++
			confirmScanRes = r.FormValue("collectorScanResult")
			if r.FormValue("fingerprint") != preview.Fingerprint {
				t.Errorf("confirm fingerprint mismatch")
			}
		default:
			t.Errorf("unexpected ControlHub path %s", r.URL.Path)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(preview)
	}))
	defer chSrv.Close()

	caB64 := base64.StdEncoding.EncodeToString([]byte(encodeServerCertPEM(t, k8sSrv)))
	kcPath := writeTempKubeconfig(t, fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: prod
clusters:
  - name: prod-us
    cluster:
      server: %s
      certificate-authority-data: %s
contexts:
  - name: prod
    context:
      cluster: prod-us
      user: reader
users:
  - name: reader
    user:
      token: %s
`, k8sSrv.URL, caB64, k8sToken))

	// Case 1: Full discovery with --auto-confirm (6 CIs: 2 nodes, 1 deploy, 1 sts, 1 vip, 1 ingress).
	var out bytes.Buffer
	summary, err := RunCollectK8s(context.Background(), CollectK8sConfig{
		ServerURL:             chSrv.URL,
		Token:                 chToken,
		Environment:           "2",
		Namespaces:            []string{"payments"},
		KubeconfigPath:        kcPath,
		MaxItems:              500,
		AutoConfirm:           true,
		Now:                   func() time.Time { return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC) },
		allowLoopbackForTests: true,
	}, &out)
	if err != nil {
		t.Fatalf("RunCollectK8s failed: %v", err)
	}
	if summary.Discovered != 6 || summary.Truncated || summary.ScanResult != model.CollectorScanResultComplete {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if !summary.Previewed || !summary.Confirmed || summary.CreatedCount != 6 {
		t.Fatalf("expected confirmed 6 creates: %+v", summary)
	}
	if previewCalls != 1 || confirmCalls != 1 || confirmScanRes != "complete" {
		t.Fatalf("calls preview=%d confirm=%d scanResult=%q", previewCalls, confirmCalls, confirmScanRes)
	}

	// Case 2: Capped at --max-items=3 MUST automatically mark collectorScanResult=incomplete!
	summaryCap, err := RunCollectK8s(context.Background(), CollectK8sConfig{
		ServerURL:             chSrv.URL,
		Token:                 chToken,
		Environment:           "2",
		Namespaces:            []string{"payments"},
		KubeconfigPath:        kcPath,
		MaxItems:              3,
		AutoConfirm:           true,
		Now:                   func() time.Time { return time.Date(2026, 12, 11, 10, 5, 0, 0, time.UTC) },
		allowLoopbackForTests: true,
	}, io.Discard)
	if err != nil {
		t.Fatalf("RunCollectK8s capped failed: %v", err)
	}
	if summaryCap.Discovered != 3 || !summaryCap.Truncated || summaryCap.ScanResult != model.CollectorScanResultIncomplete {
		t.Fatalf("capped run must mark incomplete: %+v", summaryCap)
	}
	if confirmScanRes != "incomplete" {
		t.Fatalf("confirmScanRes = %q, want incomplete", confirmScanRes)
	}

	// Case 3: --dry-run NEVER calls /confirm even when AutoConfirm=true.
	beforeConfirm := confirmCalls
	summaryDry, err := RunCollectK8s(context.Background(), CollectK8sConfig{
		ServerURL:             chSrv.URL,
		Token:                 chToken,
		Environment:           "2",
		Namespaces:            []string{"payments"},
		KubeconfigPath:        kcPath,
		DryRun:                true,
		AutoConfirm:           true,
		allowLoopbackForTests: true,
	}, io.Discard)
	if err != nil {
		t.Fatalf("RunCollectK8s dry-run failed: %v", err)
	}
	if summaryDry.Confirmed || confirmCalls != beforeConfirm {
		t.Fatalf("dry-run must never call /confirm (confirmed=%v confirmCalls=%d->%d)", summaryDry.Confirmed, beforeConfirm, confirmCalls)
	}
}

func TestCollectK8s_BoundedStringRuneSafeUTF8(t *testing.T) {
	// Multi-byte UTF-8 ("é" = 2 bytes, "中" = 3 bytes) must never be split mid-codepoint.
	for _, tc := range []struct {
		in     string
		maxLen int
		want   string
	}{
		{"  abc  ", 10, "abc"},
		{"abcde", 3, "abc"},
		{"aé", 2, "a"},
		{"aéé", 3, "aé"},
		{"中文测试", 5, "中"},
		{"中文测试", 6, "中文"},
		{"中文", 2, ""},
		{"abc", 0, ""},
	} {
		got := boundedString(tc.in, tc.maxLen)
		if !utf8.ValidString(got) {
			t.Fatalf("boundedString(%q, %d) produced invalid UTF-8: %q", tc.in, tc.maxLen, got)
		}
		if len(got) > tc.maxLen {
			t.Fatalf("boundedString(%q, %d) len=%d > %d", tc.in, tc.maxLen, len(got), tc.maxLen)
		}
		if got != tc.want {
			t.Fatalf("boundedString(%q, %d) = %q, want %q", tc.in, tc.maxLen, got, tc.want)
		}
	}
}
