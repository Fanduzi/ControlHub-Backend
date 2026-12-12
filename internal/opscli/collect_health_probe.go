package opscli

import (
	"context"
	"crypto/x509"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

type resolvedProbeTarget = netprobe.ResolvedTarget

type hostProbeLimiter = netprobe.HostLimiter

func newHostProbeLimiter() *hostProbeLimiter {
	return netprobe.NewHostLimiter()
}

func resolveProbeTarget(res model.Resource, profile map[string]any, cfg *model.ResourceProbeConfig) (resolvedProbeTarget, string, bool) {
	return netprobe.ResolveTarget(res, profile, cfg)
}

func extractSafeProfileHostPort(rt model.ResourceType, profile map[string]any) (string, int, bool) {
	return netprobe.ExtractSafeProfileHostPort(rt, profile)
}

func classifyTCPProbe(elapsed time.Duration, dialErr error, timeout time.Duration) (model.HealthStatus, string) {
	return netprobe.ClassifyTCPProbe(elapsed, dialErr, timeout)
}

type probeExecutor struct {
	policy     ProbeSSRFPolicy
	timeout    time.Duration
	nowFn      func() time.Time
	dialTCP    func(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error)
	lookupHost func(ctx context.Context, host string) ([]string, error)
	rootCAs    *x509.CertPool
	limiter    *hostProbeLimiter
}

func (e *probeExecutor) execute(ctx context.Context, target resolvedProbeTarget) (model.HealthStatus, time.Duration, string) {
	exec := &netprobe.Executor{
		Policy:     e.policy.toNetprobe(),
		Timeout:    e.timeout,
		Now:        e.nowFn,
		DialTCP:    e.dialTCP,
		LookupHost: e.lookupHost,
		RootCAs:    e.rootCAs,
		Limiter:    e.limiter,
		UserAgent:  netprobe.DefaultUserAgent,
	}
	return exec.Execute(ctx, target)
}
