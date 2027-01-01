package service

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/netprobe"
)

type stubAIProxyRoundTripper struct {
	calls int
}

func (s *stubAIProxyRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	s.calls++
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(http.NoBody),
		Header:     make(http.Header),
	}, nil
}

func TestAIProxyService_ReusesIsolatedTransportsAndClosesCleanly(t *testing.T) {
	svc := NewAIProxyService([]string{"https://llm.internal:8443"})

	c1 := svc.buildHTTPClient(false)
	c2 := svc.buildHTTPClient(false)
	c3 := svc.buildHTTPClient(true)
	c4 := svc.buildHTTPClient(true)

	if c1.Transport == nil || c1.Transport != c2.Transport {
		t.Fatalf("expected standard transport to be non-nil and reused across requests: c1=%p c2=%p", c1.Transport, c2.Transport)
	}
	if c3.Transport == nil || c3.Transport != c4.Transport {
		t.Fatalf("expected allowlisted transport to be non-nil and reused across requests: c3=%p c4=%p", c3.Transport, c4.Transport)
	}
	if c1.Transport == c3.Transport {
		t.Fatalf("expected standard and allowlisted transports to be strictly isolated: both=%p", c1.Transport)
	}

	stdTr, ok := c1.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("standard transport type = %T, want *http.Transport", c1.Transport)
	}
	allowTr, ok := c3.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("allowlisted transport type = %T, want *http.Transport", c3.Transport)
	}
	for name, tr := range map[string]*http.Transport{"standard": stdTr, "allowlisted": allowTr} {
		if !tr.ForceAttemptHTTP2 || tr.MaxIdleConns != 16 || tr.MaxIdleConnsPerHost != 4 || tr.IdleConnTimeout != 30*time.Second || tr.TLSHandshakeTimeout != 15*time.Second || tr.ResponseHeaderTimeout != aiProxyDefaultTimeout || tr.Proxy != nil {
			t.Fatalf("%s transport settings unexpected: h2=%v maxIdle=%d maxIdlePerHost=%d idle=%v tls=%v respHdr=%v proxy=%v",
				name, tr.ForceAttemptHTTP2, tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.IdleConnTimeout, tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout, tr.Proxy != nil)
		}
	}

	// Verify the two shared transports enforce distinct dial-time SSRF controls:
	// loopback is blocked on the standard pool and permitted on the allowlisted pool.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if resp, err := c1.Get(srv.URL); !errors.Is(err, netprobe.ErrTargetBlocked) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("standard transport loopback dial err = %v, want netprobe.ErrTargetBlocked", err)
	}
	resp, err := c3.Get(srv.URL)
	if err != nil {
		t.Fatalf("allowlisted transport loopback dial failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowlisted transport status = %d, want 200", resp.StatusCode)
	}

	// Close must be idempotent and safe on nil receivers.
	svc.Close()
	svc.Close()
	(*AIProxyService)(nil).Close()

	// Zero-value &AIProxyService{} must also lazily initialize and reuse isolated
	// transports safely under concurrent buildHTTPClient/Close calls.
	zeroSvc := &AIProxyService{}
	var wg sync.WaitGroup
	stdResults := make([]http.RoundTripper, 8)
	allowResults := make([]http.RoundTripper, 8)
	for i := range 8 {
		wg.Add(3)
		go func(idx int) {
			defer wg.Done()
			stdResults[idx] = zeroSvc.buildHTTPClient(false).Transport
		}(i)
		go func(idx int) {
			defer wg.Done()
			allowResults[idx] = zeroSvc.buildHTTPClient(true).Transport
		}(i)
		go func() {
			defer wg.Done()
			zeroSvc.Close()
		}()
	}
	wg.Wait()
	for i := range 8 {
		if stdResults[i] == nil || stdResults[i] != stdResults[0] {
			t.Fatalf("zero-value standard transport not reused at idx %d", i)
		}
		if allowResults[i] == nil || allowResults[i] != allowResults[0] {
			t.Fatalf("zero-value allowlisted transport not reused at idx %d", i)
		}
		if stdResults[i] == allowResults[i] {
			t.Fatalf("zero-value standard and allowlisted transports must be isolated")
		}
	}
	zeroSvc.Close()
}

func TestAIProxyService_WithTransportOverrideStillWins(t *testing.T) {
	customRT := &stubAIProxyRoundTripper{}
	svc := NewAIProxyService([]string{"https://llm.internal:8443"}).WithTransport(customRT)
	defer svc.Close()

	cStd := svc.buildHTTPClient(false)
	cAllow := svc.buildHTTPClient(true)

	if cStd.Transport != customRT {
		t.Fatalf("expected standard buildHTTPClient to use custom RoundTripper, got %T", cStd.Transport)
	}
	if cAllow.Transport != customRT {
		t.Fatalf("expected allowlisted buildHTTPClient to use custom RoundTripper, got %T", cAllow.Transport)
	}
}
