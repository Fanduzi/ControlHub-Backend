// Package model provides domain entities for local Agent Bridge distribution metadata.
package model

// AgentBridgeInstallInfoResponse describes how to install and configure the
// optional local controlhub-agent-bridge companion daemon.
type AgentBridgeInstallInfoResponse struct {
	Version              string   `json:"version"`
	DefaultListenAddr    string   `json:"defaultListenAddr"`
	GitHubReleaseBaseURL string   `json:"githubReleaseBaseUrl"`
	HostedPlatforms      []string `json:"hostedPlatforms"`
	InstallScriptPath    string   `json:"installScriptPath"`
	InstallPs1Path       string   `json:"installPs1Path"`
}
