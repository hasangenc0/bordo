package server

import (
	"net/http"
	"os"
	"time"
)

const (
	defaultLLMURL   = "https://api.deepseek.com/chat/completions"
	defaultLLMModel = "deepseek-flash"
)

// LLMClient holds the settings of the OpenAI-compatible model endpoint (DeepSeek by default). The
// loop that uses it lives in internal/harness; this only carries what 'bordo setup' and the
// environment configure. Anthropic is configured through ANTHROPIC_API_KEY instead (see
// newProvider).
type LLMClient struct {
	Token  string
	Model  string
	APIURL string
	http   *http.Client
}

// NewLLMClient reads the endpoint settings.
// DEEPSEEK_API_KEY — API key for the LLM provider
// BORDO_LLM_MODEL  — model name override (default: deepseek-flash)
// BORDO_LLM_URL    — completions endpoint override (default: https://api.deepseek.com/chat/completions)
func NewLLMClient(apiKey string) *LLMClient {
	token := os.Getenv("DEEPSEEK_API_KEY")
	if token == "" {
		token = apiKey
	}
	model := os.Getenv("BORDO_LLM_MODEL")
	if model == "" {
		model = defaultLLMModel
	}
	apiURL := os.Getenv("BORDO_LLM_URL")
	if apiURL == "" {
		apiURL = defaultLLMURL
	}
	return &LLMClient{Token: token, Model: model, APIURL: apiURL, http: &http.Client{Timeout: 180 * time.Second}}
}
