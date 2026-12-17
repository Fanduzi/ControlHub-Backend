// Package model provides domain entities for the optional stateless AI chat proxy.
package model

const (
	// AIProxyProviderOpenAI identifies OpenAI-compatible /chat/completions upstreams.
	AIProxyProviderOpenAI = "openai"
	// AIProxyProviderAnthropic identifies Anthropic /messages upstreams.
	AIProxyProviderAnthropic = "anthropic"
)

// AIProxyMessage represents one chat turn sent to an upstream LLM provider.
type AIProxyMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// AIProxyChatRequest is the stateless relay request accepted by POST /ai-assistant/proxy/chat.
// Credentials and prompt bodies are never logged or persisted.
type AIProxyChatRequest struct {
	Provider    string           `json:"provider"`
	BaseURL     string           `json:"baseUrl"`
	APIKey      string           `json:"apiKey"`
	Model       string           `json:"model"`
	Messages    []AIProxyMessage `json:"messages"`
	Temperature *float64         `json:"temperature,omitempty"`
	MaxTokens   *int             `json:"maxTokens,omitempty"`
}

// AIProxyUsage reports normalized token usage returned by the upstream model.
type AIProxyUsage struct {
	PromptTokens     int `json:"promptTokens"`
	CompletionTokens int `json:"completionTokens"`
}

// AIProxyChatResponse is the normalized completion returned by POST /ai-assistant/proxy/chat.
type AIProxyChatResponse struct {
	Content string        `json:"content"`
	Model   string        `json:"model"`
	Usage   *AIProxyUsage `json:"usage,omitempty"`
}
