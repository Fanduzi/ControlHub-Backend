//go:build integration

package opscli

// AllowLoopbackK8sForIntegrationTest enables loopback dialing strictly for
// integration tests targeting an in-process httptest TLS mock Kubernetes server.
// Because this file is gated by `//go:build integration`, it is never compiled
// into production binaries.
func AllowLoopbackK8sForIntegrationTest(cfg *CollectK8sConfig) {
	if cfg != nil {
		cfg.allowLoopbackForTests = true
	}
}
