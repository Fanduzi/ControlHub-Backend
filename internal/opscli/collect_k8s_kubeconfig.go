package opscli

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oasdiff/yaml"
)

const (
	defaultInClusterTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultInClusterCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	maxKubeconfigBytes        = 2 << 20   // 2 MiB
	maxK8sCertBytes           = 512 << 10 // 512 KiB
	maxK8sTokenBytes          = 16 << 10  // 16 KiB
)

// ErrKubeconfigExecUnsupported is returned whenever a kubeconfig references an
// external exec or auth-provider plugin. The read-only K8s collector strictly
// refuses arbitrary local binary execution from kubeconfig files ([W2-P0-3]).
var ErrKubeconfigExecUnsupported = errors.New("kubeconfig exec/auth-provider plugins are strictly refused by ControlHub read-only collector")

type k8sAPIConfig struct {
	ServerURL   string
	ClusterName string
	BearerToken string
	RootCAs     *x509.CertPool
	ClientCerts []tls.Certificate
}

type rawKubeconfig struct {
	CurrentContext string              `json:"current-context" yaml:"current-context"`
	Clusters       []rawKubeClusterEnt `json:"clusters" yaml:"clusters"`
	Contexts       []rawKubeContextEnt `json:"contexts" yaml:"contexts"`
	Users          []rawKubeUserEnt    `json:"users" yaml:"users"`
}

type rawKubeClusterEnt struct {
	Name    string         `json:"name" yaml:"name"`
	Cluster rawKubeCluster `json:"cluster" yaml:"cluster"`
}

type rawKubeCluster struct {
	Server                   string `json:"server" yaml:"server"`
	CertificateAuthority     string `json:"certificate-authority" yaml:"certificate-authority"`
	CertificateAuthorityData string `json:"certificate-authority-data" yaml:"certificate-authority-data"`
	InsecureSkipTLSVerify    bool   `json:"insecure-skip-tls-verify" yaml:"insecure-skip-tls-verify"`
}

type rawKubeContextEnt struct {
	Name    string         `json:"name" yaml:"name"`
	Context rawKubeContext `json:"context" yaml:"context"`
}

type rawKubeContext struct {
	Cluster string `json:"cluster" yaml:"cluster"`
	User    string `json:"user" yaml:"user"`
}

type rawKubeUserEnt struct {
	Name string      `json:"name" yaml:"name"`
	User rawKubeUser `json:"user" yaml:"user"`
}

type rawKubeUser struct {
	Token                 string `json:"token" yaml:"token"`
	TokenFile             string `json:"tokenFile" yaml:"tokenFile"`
	ClientCertificate     string `json:"client-certificate" yaml:"client-certificate"`
	ClientCertificateData string `json:"client-certificate-data" yaml:"client-certificate-data"`
	ClientKey             string `json:"client-key" yaml:"client-key"`
	ClientKeyData         string `json:"client-key-data" yaml:"client-key-data"`
	Exec                  any    `json:"exec" yaml:"exec"`
	AuthProvider          any    `json:"auth-provider" yaml:"auth-provider"`
}

func loadK8sAPIConfig(cfg CollectK8sConfig, getenv func(string) string) (k8sAPIConfig, error) {
	if strings.TrimSpace(cfg.KubeconfigPath) != "" {
		return loadK8sConfigFromKubeconfig(cfg.KubeconfigPath, cfg.KubeContext)
	}
	return loadK8sConfigInCluster(cfg, getenv)
}

func loadK8sConfigInCluster(cfg CollectK8sConfig, getenv func(string) string) (k8sAPIConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	host := strings.TrimSpace(getenv("KUBERNETES_SERVICE_HOST"))
	port := strings.TrimSpace(getenv("KUBERNETES_SERVICE_PORT"))
	if host == "" || port == "" {
		return k8sAPIConfig{}, errors.New("in-cluster Kubernetes config unavailable (set --kubeconfig or run inside a Pod with KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT)")
	}
	tokenPath := cfg.inClusterTokenPath
	if tokenPath == "" {
		tokenPath = defaultInClusterTokenPath
	}
	caPath := cfg.inClusterCAPath
	if caPath == "" {
		caPath = defaultInClusterCAPath
	}

	tokenBytes, err := readBoundedRegularFile(tokenPath, maxK8sTokenBytes)
	if err != nil {
		return k8sAPIConfig{}, fmt.Errorf("read in-cluster service account token: %w", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		return k8sAPIConfig{}, errors.New("in-cluster service account token is empty")
	}

	caBytes, err := readBoundedRegularFile(caPath, maxK8sCertBytes)
	if err != nil {
		return k8sAPIConfig{}, fmt.Errorf("read in-cluster CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return k8sAPIConfig{}, errors.New("in-cluster CA certificate contains no valid PEM certs")
	}

	serverURL := "https://" + net.JoinHostPort(host, port)
	return k8sAPIConfig{
		ServerURL:   serverURL,
		ClusterName: "in-cluster",
		BearerToken: token,
		RootCAs:     pool,
	}, nil
}

func loadK8sConfigFromKubeconfig(path, contextOverride string) (k8sAPIConfig, error) {
	raw, err := readBoundedRegularFile(path, maxKubeconfigBytes)
	if err != nil {
		return k8sAPIConfig{}, fmt.Errorf("read kubeconfig: %w", err)
	}
	var kc rawKubeconfig
	if err := yaml.Unmarshal(raw, &kc); err != nil {
		return k8sAPIConfig{}, fmt.Errorf("parse kubeconfig YAML: %w", err)
	}

	ctxName := strings.TrimSpace(contextOverride)
	if ctxName == "" {
		ctxName = strings.TrimSpace(kc.CurrentContext)
	}
	if ctxName == "" {
		return k8sAPIConfig{}, errors.New("kubeconfig has no current-context (pass --context)")
	}

	var selectedCtx *rawKubeContext
	for i := range kc.Contexts {
		if kc.Contexts[i].Name == ctxName {
			selectedCtx = &kc.Contexts[i].Context
			break
		}
	}
	if selectedCtx == nil {
		return k8sAPIConfig{}, fmt.Errorf("kubeconfig context %q not found", ctxName)
	}

	var selectedCluster *rawKubeCluster
	for i := range kc.Clusters {
		if kc.Clusters[i].Name == selectedCtx.Cluster {
			selectedCluster = &kc.Clusters[i].Cluster
			break
		}
	}
	if selectedCluster == nil {
		return k8sAPIConfig{}, fmt.Errorf("kubeconfig cluster %q not found", selectedCtx.Cluster)
	}
	if selectedCluster.InsecureSkipTLSVerify {
		return k8sAPIConfig{}, errors.New("kubeconfig insecure-skip-tls-verify is strictly forbidden; configure certificate-authority or certificate-authority-data")
	}

	var selectedUser *rawKubeUser
	for i := range kc.Users {
		if kc.Users[i].Name == selectedCtx.User {
			selectedUser = &kc.Users[i].User
			break
		}
	}
	if selectedUser == nil {
		return k8sAPIConfig{}, fmt.Errorf("kubeconfig user %q not found", selectedCtx.User)
	}
	if selectedUser.Exec != nil || selectedUser.AuthProvider != nil {
		return k8sAPIConfig{}, ErrKubeconfigExecUnsupported
	}

	baseDir := filepath.Dir(path)
	caPEM, err := loadKubeconfigMaterial(baseDir, selectedCluster.CertificateAuthorityData, selectedCluster.CertificateAuthority, maxK8sCertBytes)
	if err != nil {
		return k8sAPIConfig{}, fmt.Errorf("kubeconfig CA certificate: %w", err)
	}
	if len(caPEM) == 0 {
		return k8sAPIConfig{}, errors.New("kubeconfig cluster must provide certificate-authority or certificate-authority-data")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return k8sAPIConfig{}, errors.New("kubeconfig CA certificate contains no valid PEM certs")
	}

	token := strings.TrimSpace(selectedUser.Token)
	if token == "" && strings.TrimSpace(selectedUser.TokenFile) != "" {
		tb, err := readBoundedRegularFile(resolveRelativePath(baseDir, selectedUser.TokenFile), maxK8sTokenBytes)
		if err != nil {
			return k8sAPIConfig{}, fmt.Errorf("read kubeconfig tokenFile: %w", err)
		}
		token = strings.TrimSpace(string(tb))
	}

	var clientCerts []tls.Certificate
	certPEM, err := loadKubeconfigMaterial(baseDir, selectedUser.ClientCertificateData, selectedUser.ClientCertificate, maxK8sCertBytes)
	if err != nil {
		return k8sAPIConfig{}, fmt.Errorf("kubeconfig client certificate: %w", err)
	}
	keyPEM, err := loadKubeconfigMaterial(baseDir, selectedUser.ClientKeyData, selectedUser.ClientKey, maxK8sCertBytes)
	if err != nil {
		return k8sAPIConfig{}, fmt.Errorf("kubeconfig client key: %w", err)
	}
	if len(certPEM) > 0 || len(keyPEM) > 0 {
		if len(certPEM) == 0 || len(keyPEM) == 0 {
			return k8sAPIConfig{}, errors.New("kubeconfig client certificate and key must both be provided")
		}
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return k8sAPIConfig{}, fmt.Errorf("parse kubeconfig client certificate pair: %w", err)
		}
		clientCerts = append(clientCerts, pair)
	}
	if token == "" && len(clientCerts) == 0 {
		return k8sAPIConfig{}, errors.New("kubeconfig user must configure token, tokenFile, or client certificate/key")
	}

	return k8sAPIConfig{
		ServerURL:   strings.TrimRight(strings.TrimSpace(selectedCluster.Server), "/"),
		ClusterName: selectedCtx.Cluster,
		BearerToken: token,
		RootCAs:     pool,
		ClientCerts: clientCerts,
	}, nil
}

func loadKubeconfigMaterial(baseDir, b64Data, filePath string, limit int64) ([]byte, error) {
	if trimmed := strings.TrimSpace(b64Data); trimmed != "" {
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid base64 data: %w", err)
		}
		if int64(len(decoded)) > limit {
			return nil, fmt.Errorf("material exceeds %d bytes", limit)
		}
		return decoded, nil
	}
	if trimmed := strings.TrimSpace(filePath); trimmed != "" {
		return readBoundedRegularFile(resolveRelativePath(baseDir, trimmed), limit)
	}
	return nil, nil
}

func resolveRelativePath(baseDir, p string) string {
	trimmed := strings.TrimSpace(p)
	if filepath.IsAbs(trimmed) || baseDir == "" {
		return trimmed
	}
	return filepath.Join(baseDir, trimmed)
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size %d bytes", path, maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size %d bytes", path, maxBytes)
	}
	return data, nil
}

// buildSafeK8sHTTPClient constructs a dedicated Kubernetes API HTTPS client
// completely isolated from the ControlHub client, enforcing TLS 1.2+ CA
// pinning, no proxy, no redirects, and dial-time metadata/loopback/NAT64 SSRF
// blocking ([W2-P0-3]).
func buildSafeK8sHTTPClient(apiCfg k8sAPIConfig, policy ProbeSSRFPolicy, timeout time.Duration) (*http.Client, string, error) {
	u, err := url.Parse(strings.TrimSpace(apiCfg.ServerURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return nil, "", errors.New("kubernetes API server URL must be a valid https:// URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", errors.New("kubernetes API server URL must not contain userinfo, query parameters, or fragments")
	}
	host := u.Hostname()
	if err := policy.ValidateHostname(host); err != nil {
		return nil, "", fmt.Errorf("kubernetes API server host blocked: %w", err)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := policy.ValidateAddr(addr); err != nil {
			return nil, "", fmt.Errorf("kubernetes API server address blocked: %w", err)
		}
	}
	if apiCfg.RootCAs == nil {
		return nil, "", errors.New("kubernetes API client requires pinned CA certificates")
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := policy.NewDialer(timeout)
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			RootCAs:            apiCfg.RootCAs,
			Certificates:       apiCfg.ClientCerts,
			InsecureSkipVerify: false,
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client, strings.TrimRight(u.String(), "/"), nil
}
