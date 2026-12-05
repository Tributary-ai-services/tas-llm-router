package providers

import (
	"context"
	"errors"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// Core provider interface - all providers must implement
type LLMProvider interface {
	GetCapabilities() types.ProviderCapabilities
	GetProviderName() string
	ChatCompletion(ctx context.Context, req *types.ChatRequest) (*types.ChatResponse, error)
	StreamCompletion(ctx context.Context, req *types.ChatRequest) (<-chan *types.ChatChunk, error)
	EstimateCost(req *types.ChatRequest) (*types.CostEstimate, error)
	HealthCheck(ctx context.Context) error
}

// Advanced feature interfaces
type FunctionCallingProvider interface {
	LLMProvider
	SupportsFunctionCalling() bool
	SupportsParallelFunctions() bool
}

type VisionProvider interface {
	LLMProvider
	SupportsVision() bool
	GetSupportedImageFormats() []string
}

type StructuredOutputProvider interface {
	LLMProvider
	SupportsStructuredOutput() bool
	SupportsStrictMode() bool // OpenAI's strict JSON schema mode
}

type BatchProvider interface {
	LLMProvider
	SupportsBatch() bool
	CreateBatch(ctx context.Context, req *types.BatchRequest) (*types.BatchResponse, error)
}

type AssistantProvider interface {
	LLMProvider
	SupportsAssistants() bool
	CreateAssistant(ctx context.Context, req *types.AssistantRequest) (*types.AssistantResponse, error)
}

// EmbeddingProvider is implemented by providers that expose a text-embeddings
// endpoint (OpenAI). The server type-asserts for it to serve POST /v1/embeddings.
type EmbeddingProvider interface {
	LLMProvider
	Embeddings(ctx context.Context, req *types.EmbeddingRequest) (*types.EmbeddingResponse, error)
}

// TokenCounter is implemented by providers that expose an exact token-count
// endpoint (Anthropic). The server type-asserts for it to serve
// POST /v1/messages/count_tokens.
type TokenCounter interface {
	LLMProvider
	CountTokens(ctx context.Context, req *types.ChatRequest) (int, error)
}

// ErrUnpriced is returned by EstimateCost for a model whose entry declares no
// price. An unknown price is not a price of zero: cost-optimized routing skips
// the candidate rather than treating it as free, and accounting records the
// call as unpriced rather than as $0.
var ErrUnpriced = errors.New("model has no configured price")
