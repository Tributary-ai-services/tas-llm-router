package openai

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sashabaranov/go-openai"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/instrumentation"
	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/upstreamkey"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
)

// OpenAIProvider implements the LLMProvider interface for OpenAI
type OpenAIProvider struct {
	client *openai.Client
	config *OpenAIConfig
	logger *logrus.Logger
}

// OpenAIConfig holds OpenAI-specific configuration
type OpenAIConfig struct {
	APIKey  string            `yaml:"api_key"`
	BaseURL string            `yaml:"base_url"`
	OrgID   string            `yaml:"org_id"`
	Models  []types.ModelInfo `yaml:"models"`
	Timeout time.Duration     `yaml:"timeout"`

	// Name is the provider's identity (metrics, billing, events, BYOK) when it
	// is registered from a named entry; empty means the legacy "openai".
	Name string `yaml:"-"`
	// DisplayName is the human label from the provider entry, if any.
	DisplayName string `yaml:"-"`
	// Features overrides the vendor extensions this provider may be sent; nil
	// means the first-party OpenAI set (the pre-named-provider behaviour).
	Features *providers.Features `yaml:"-"`
	// Configured marks a provider added by configuration (a providers.list /
	// PROVIDERS_FILE entry) rather than the built-in "openai". Its
	// provider-level capability card is then built from its own entry, never
	// from OpenAI's (AIQG-137).
	Configured bool `yaml:"-"`
}

// NewOpenAIProvider creates a new OpenAI provider instance
func NewOpenAIProvider(config *OpenAIConfig, logger *logrus.Logger) *OpenAIProvider {
	clientConfig := openai.DefaultConfig(config.APIKey)

	if config.BaseURL != "" {
		clientConfig.BaseURL = config.BaseURL
	}
	if config.OrgID != "" {
		clientConfig.OrgID = config.OrgID
	}

	client := openai.NewClientWithConfig(clientConfig)

	return &OpenAIProvider{
		client: client,
		config: config,
		logger: logger,
	}
}

// clientFor returns a per-request client keyed by the BYOK override on ctx
// (Plan #14), or the statically-configured client when none is set. Inert until
// a tenant stores a key, so default traffic is unchanged.
func (p *OpenAIProvider) clientFor(ctx context.Context) *openai.Client {
	// For, not From: a key resolved for another provider is never ours to send.
	key := upstreamkey.For(ctx, p.GetProviderName())
	if key == "" {
		return p.client
	}
	cc := openai.DefaultConfig(key)
	if p.config.BaseURL != "" {
		cc.BaseURL = p.config.BaseURL
	}
	if p.config.OrgID != "" {
		cc.OrgID = p.config.OrgID
	}
	return openai.NewClientWithConfig(cc)
}

// GetProviderName returns the provider's configured name -- its identity for
// metrics, billing, events and BYOK. "openai" for the legacy entry.
func (p *OpenAIProvider) GetProviderName() string {
	if p.config != nil && p.config.Name != "" {
		return p.config.Name
	}
	return "openai"
}

// EndpointBaseURL is the base URL this provider calls (implements
// providers.EndpointReporter): the configured base_url, or the OpenAI default.
// For kind openai it includes the API version path, as the SDK's does.
func (p *OpenAIProvider) EndpointBaseURL() string {
	if p.config != nil && p.config.BaseURL != "" {
		return p.config.BaseURL
	}
	return openai.DefaultConfig("").BaseURL
}

// ProviderKind reports the wire protocol (implements providers.KindReporter).
func (p *OpenAIProvider) ProviderKind() providers.Kind { return providers.KindOpenAI }

// Features reports the vendor extensions this provider may be sent
// (implements providers.FeatureReporter).
func (p *OpenAIProvider) Features() providers.Features {
	if p.config != nil && p.config.Features != nil {
		return *p.config.Features
	}
	return providers.NativeFeatures(providers.KindOpenAI)
}

// GetCapabilities returns the capabilities of the OpenAI provider
// hasRestrictedParams reports whether a model takes OpenAI's restricted
// restricted-era parameter set. It reads the DECLARED catalog flag rather than
// pattern-matching the name: a prefix rule is a guess that silently
// mis-handles the next family OpenAI ships, and this catalog is generated from
// one table so declaring it costs nothing. An unknown model falls back to the
// classic parameter set, which is the pre-RT-5 behaviour and therefore cannot
// regress a model that works today.
func (p *OpenAIProvider) hasRestrictedParams(model string) bool {
	for _, m := range p.config.Models {
		if strings.EqualFold(m.Name, model) || strings.EqualFold(m.ProviderModelID, model) {
			return m.RestrictedParams
		}
	}
	return false
}

func (p *OpenAIProvider) GetCapabilities() types.ProviderCapabilities {
	if p.config.Configured {
		return providers.ConfiguredCapabilities(p.GetProviderName(), p.config.DisplayName,
			providers.KindOpenAI, p.config.Models, p.Features())
	}
	return types.ProviderCapabilities{
		ProviderName:              p.GetProviderName(),
		DisplayName:               p.config.DisplayName,
		ProviderKind:              string(providers.KindOpenAI),
		SupportedModels:           p.config.Models,
		SupportsFunctions:         true,
		SupportsParallelFunctions: true,
		// EFFECTIVE (gateway) capability, not the vendor's: the request
		// translation layer has no arm for multimodal image content, so vision
		// does not work end-to-end through the gateway even though OpenAI
		// supports it. Reporting the vendor flag here misleads an integrator who
		// checks /v1/capabilities before building (#174). Flip to true only when
		// the translation layer carries image content.
		SupportsVision:           false,
		SupportsStructuredOutput: true,
		SupportsStreaming:        true,
		SupportsAssistants:       p.Features().Assistants,
		SupportsBatch:            p.Features().Batch,
		MaxContextWindow:         128000, // GPT-4 context window
		SupportedImageFormats:    []string{"png", "jpeg", "webp", "gif"},
		CostPer1KTokens: types.CostStructure{
			InputCostPer1K:  0.005, // Default GPT-4 pricing
			OutputCostPer1K: 0.015,
			Currency:        "USD",
		},
		OpenAISpecific: &types.OpenAICapabilities{
			SupportsJSONSchema:        true,
			SupportsStrictMode:        true,
			SupportsLogProbs:          true,
			SupportsSeed:              true,
			SupportsSystemFingerprint: true,
			SupportsParallelFunctions: true,
			MaxFunctionCalls:          10,
			SupportedResponseFormats:  []string{"text", "json_object", "json_schema"},
		},
	}
}

// ChatCompletion performs a chat completion request
func (p *OpenAIProvider) ChatCompletion(ctx context.Context, req *types.ChatRequest) (*types.ChatResponse, error) {
	// Convert our request to OpenAI format
	openaiReq, err := p.convertToOpenAIRequest(req)
	if err != nil {
		p.logger.WithError(err).Error("Failed to convert request to OpenAI format")
		return nil, fmt.Errorf("failed to convert request: %w", err)
	}

	// AIQG: mirror StreamCompletion — stamp forwarded + wire httptrace
	// so the response event carries gateway_ingress_ms and
	// vendor_ttfb_ms. Both are no-ops outside AIQG mode.
	instrumentation.StampForwarded(ctx)
	ctx = instrumentation.Attach(ctx)

	// Make the API call
	resp, err := p.clientFor(ctx).CreateChatCompletion(ctx, *openaiReq)
	if err != nil {
		p.logger.WithError(err).Error("OpenAI API call failed")
		return nil, fmt.Errorf("openai api call failed: %w", err)
	}

	// Convert response back to our format
	return p.convertFromOpenAIResponse(&resp, req), nil
}

// StreamCompletion performs a streaming chat completion request
func (p *OpenAIProvider) StreamCompletion(ctx context.Context, req *types.ChatRequest) (<-chan *types.ChatChunk, error) {
	// Convert our request to OpenAI format
	openaiReq, err := p.convertToOpenAIRequest(req)
	if err != nil {
		p.logger.WithError(err).Error("Failed to convert request to OpenAI format")
		return nil, fmt.Errorf("failed to convert request: %w", err)
	}

	// Enable streaming
	openaiReq.Stream = true

	// AIQG: stamp the moment the request is handed to the vendor client
	// and wire httptrace so GotFirstResponseByte → StampTTFB populates
	// vendor_ttfb_ms. Both are no-ops outside AIQG mode.
	instrumentation.StampForwarded(ctx)
	ctx = instrumentation.Attach(ctx)

	// Make the streaming API call
	stream, err := p.clientFor(ctx).CreateChatCompletionStream(ctx, *openaiReq)
	if err != nil {
		p.logger.WithError(err).Error("OpenAI streaming API call failed")
		return nil, fmt.Errorf("openai streaming api call failed: %w", err)
	}

	// Create our response channel
	chunks := make(chan *types.ChatChunk, 100)

	// Start goroutine to process stream
	go func() {
		defer close(chunks)
		defer stream.Close()
		defer instrumentation.StampLastChunk(ctx)

		ttftStamped := false
		for {
			response, err := stream.Recv()
			if err != nil {
				// EOF is the normal end of stream. Any other error is a
				// mid-stream failure: emit a terminal error frame so the gateway
				// can signal it on the wire, rather than closing silently (which
				// is byte-indistinguishable from a complete response).
				if err.Error() != "EOF" {
					p.logger.WithError(err).Error("Error receiving stream chunk")
					select {
					case chunks <- &types.ChatChunk{Error: &types.StreamError{
						Message: err.Error(), Type: "upstream_stream_error"}}:
					case <-ctx.Done():
					}
				}
				return
			}

			// AIQG: per the architect-review fix (§4 Risk #5), TTFT must
			// be the first non-empty content delta — not the first Recv.
			// OpenAI's first chunk is typically a role announcement
			// (Delta.Role = "assistant", Delta.Content = "") which is not
			// generated content. hasContent below is true only when the
			// chunk carries actual model output (content text or a
			// tool-call argument fragment).
			hasContent := openaiChunkHasContent(&response)
			if hasContent && !ttftStamped {
				instrumentation.StampTTFT(ctx)
				ttftStamped = true
			}
			instrumentation.StampChunk(ctx, hasContent)

			// Convert chunk to our format
			chunk := p.convertFromOpenAIChunk(&response, req)
			select {
			case chunks <- chunk:
			case <-ctx.Done():
				return
			}
		}
	}()

	return chunks, nil
}

// openaiChunkHasContent reports whether a streaming chunk carries actual
// generated content (text or tool-call argument fragment), as opposed to
// a role announcement, empty heartbeat, or finish-reason-only frame.
// Used by AIQG TTFT detection.
func openaiChunkHasContent(resp *openai.ChatCompletionStreamResponse) bool {
	if resp == nil {
		return false
	}
	for _, choice := range resp.Choices {
		if choice.Delta.Content != "" {
			return true
		}
		// Tool-call argument fragments count as content — they're what
		// the model generated and they drive cost in agentic flows.
		for _, tc := range choice.Delta.ToolCalls {
			if tc.Function.Arguments != "" || tc.Function.Name != "" {
				return true
			}
		}
		// Legacy function_call API (non-tool-calls path).
		if choice.Delta.FunctionCall != nil &&
			(choice.Delta.FunctionCall.Arguments != "" || choice.Delta.FunctionCall.Name != "") {
			return true
		}
	}
	return false
}

// EstimateCost estimates the cost for a chat completion request
func (p *OpenAIProvider) EstimateCost(req *types.ChatRequest) (*types.CostEstimate, error) {
	// Find model info
	var modelInfo *types.ModelInfo
	for _, model := range p.config.Models {
		if model.Name == req.Model || model.ProviderModelID == req.Model {
			modelInfo = &model
			break
		}
	}

	if modelInfo == nil {
		return nil, fmt.Errorf("model %s not found in configuration", req.Model)
	}
	if modelInfo.Unpriced {
		// No price is not a price of $0: an unpriced model must never win
		// cost-optimized routing by looking free.
		return nil, fmt.Errorf("model %s on %s: %w", req.Model, p.GetProviderName(), providers.ErrUnpriced)
	}

	// Estimate input tokens (rough approximation)
	inputTokens := p.estimateTokens(req)

	// Estimate output tokens (use max_tokens or default)
	outputTokens := 100 // default
	if req.MaxTokens != nil {
		outputTokens = *req.MaxTokens
	}

	totalTokens := inputTokens + outputTokens
	inputCost := float64(inputTokens) * modelInfo.InputCostPer1K / 1000
	outputCost := float64(outputTokens) * modelInfo.OutputCostPer1K / 1000
	totalCost := inputCost + outputCost

	return &types.CostEstimate{
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		TotalTokens:     totalTokens,
		InputCost:       inputCost,
		OutputCost:      outputCost,
		TotalCost:       totalCost,
		CostPer1KTokens: (modelInfo.InputCostPer1K + modelInfo.OutputCostPer1K) / 2,
	}, nil
}

// ListModelIDs returns the ids of every model the account currently offers, via
// the OpenAI ListModels API. It satisfies registry/adapters.OpenAIModelLister so
// the model registry can discover live models from this provider (epic #2).
func (p *OpenAIProvider) ListModelIDs(ctx context.Context) ([]string, error) {
	list, err := p.client.ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("openai list models: %w", err)
	}
	ids := make([]string, 0, len(list.Models))
	for _, m := range list.Models {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// HealthCheck performs a health check on the OpenAI API
func (p *OpenAIProvider) HealthCheck(ctx context.Context) error {
	// Simple health check using models endpoint
	_, err := p.client.ListModels(ctx)
	if err != nil {
		p.logger.WithError(err).Error("OpenAI health check failed")
		return fmt.Errorf("openai health check failed: %w", err)
	}

	p.logger.Debug("OpenAI health check passed")
	return nil
}

// Interface implementations for advanced features

// SupportsFunctionCalling implements FunctionCallingProvider
func (p *OpenAIProvider) SupportsFunctionCalling() bool {
	return true
}

// SupportsParallelFunctions implements FunctionCallingProvider
func (p *OpenAIProvider) SupportsParallelFunctions() bool {
	return true
}

// SupportsVision implements VisionProvider
func (p *OpenAIProvider) SupportsVision() bool {
	// Effective gateway capability: the translation layer does not carry image
	// content (#174). Not the vendor's raw flag.
	return false
}

// GetSupportedImageFormats implements VisionProvider
func (p *OpenAIProvider) GetSupportedImageFormats() []string {
	return []string{"png", "jpeg", "webp", "gif"}
}

// SupportsStructuredOutput implements StructuredOutputProvider
func (p *OpenAIProvider) SupportsStructuredOutput() bool {
	return true
}

// SupportsStrictMode implements StructuredOutputProvider
func (p *OpenAIProvider) SupportsStrictMode() bool {
	return true
}

// SupportsBatch implements BatchProvider
func (p *OpenAIProvider) SupportsBatch() bool {
	return p.Features().Batch
}

// CreateBatch implements BatchProvider
func (p *OpenAIProvider) CreateBatch(ctx context.Context, req *types.BatchRequest) (*types.BatchResponse, error) {
	// Convert to OpenAI batch request format
	openaiReq := openai.CreateBatchRequest{
		InputFileID:      req.InputFileID,
		Endpoint:         openai.BatchEndpoint(req.Endpoint),
		CompletionWindow: req.CompletionWindow,
		Metadata:         req.Metadata,
	}

	resp, err := p.client.CreateBatch(ctx, openaiReq)
	if err != nil {
		return nil, fmt.Errorf("failed to create batch: %w", err)
	}

	// Helper function to safely get string from pointer
	getStringPtr := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}

	// Helper function to safely get int64 from pointer int
	getInt64Ptr := func(i *int) int64 {
		if i == nil {
			return 0
		}
		return int64(*i)
	}

	// Convert response
	return &types.BatchResponse{
		ID:               resp.ID,
		Object:           resp.Object,
		Endpoint:         string(resp.Endpoint),
		InputFileID:      resp.InputFileID,
		CompletionWindow: resp.CompletionWindow,
		Status:           resp.Status,
		OutputFileID:     getStringPtr(resp.OutputFileID),
		ErrorFileID:      getStringPtr(resp.ErrorFileID),
		CreatedAt:        int64(resp.CreatedAt),
		InProgressAt:     getInt64Ptr(resp.InProgressAt),
		ExpiresAt:        getInt64Ptr(resp.ExpiresAt),
		CompletedAt:      getInt64Ptr(resp.CompletedAt),
		FailedAt:         getInt64Ptr(resp.FailedAt),
		ExpiredAt:        getInt64Ptr(resp.ExpiredAt),
		CancelledAt:      getInt64Ptr(resp.CancelledAt),
		RequestCounts: types.BatchRequestCounts{
			Total:     resp.RequestCounts.Total,
			Completed: resp.RequestCounts.Completed,
			Failed:    resp.RequestCounts.Failed,
		},
		Metadata: resp.Metadata,
	}, nil
}

// SupportsAssistants implements AssistantProvider
func (p *OpenAIProvider) SupportsAssistants() bool {
	return p.Features().Assistants
}

// CreateAssistant implements AssistantProvider
func (p *OpenAIProvider) CreateAssistant(ctx context.Context, req *types.AssistantRequest) (*types.AssistantResponse, error) {
	// Convert tools
	var tools []openai.AssistantTool
	for _, tool := range req.Tools {
		if tool.Type == "function" {
			tools = append(tools, openai.AssistantTool{
				Type: openai.AssistantToolTypeFunction,
				Function: &openai.FunctionDefinition{
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					Parameters:  tool.Function.Parameters,
				},
			})
		}
	}

	// Convert to OpenAI assistant request
	openaiReq := openai.AssistantRequest{
		Model:        req.Model,
		Name:         &req.Name,
		Description:  &req.Description,
		Instructions: &req.Instructions,
		Tools:        tools,
		FileIDs:      req.FileIDs,
		Metadata:     req.Metadata,
	}

	resp, err := p.client.CreateAssistant(ctx, openaiReq)
	if err != nil {
		return nil, fmt.Errorf("failed to create assistant: %w", err)
	}

	// Convert response tools back
	var responseTools []types.Tool
	for _, tool := range resp.Tools {
		if tool.Type == openai.AssistantToolTypeFunction && tool.Function != nil {
			responseTools = append(responseTools, types.Tool{
				Type: "function",
				Function: types.Function{
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					Parameters:  tool.Function.Parameters,
				},
			})
		}
	}

	return &types.AssistantResponse{
		ID:           resp.ID,
		Object:       resp.Object,
		CreatedAt:    resp.CreatedAt,
		Name:         getString(resp.Name),
		Description:  getString(resp.Description),
		Model:        resp.Model,
		Instructions: getString(resp.Instructions),
		Tools:        responseTools,
		FileIDs:      resp.FileIDs,
		Metadata:     resp.Metadata,
	}, nil
}

// Helper functions

// convertToOpenAIRequest converts our unified request to OpenAI's format
func (p *OpenAIProvider) convertToOpenAIRequest(req *types.ChatRequest) (*openai.ChatCompletionRequest, error) {
	// Convert messages
	var messages []openai.ChatCompletionMessage
	for _, msg := range req.Messages {
		openaiMsg := openai.ChatCompletionMessage{
			Role:       msg.Role,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}

		// A tool result must be a STRING on this vendor -- OpenAI rejects
		// multipart content on the tool role -- so a tool result carrying an
		// image (which only the Anthropic surface can produce) is flattened to
		// its text here. Sending the blocks instead would 400 the whole
		// request, which is worse than losing an image this vendor cannot
		// accept in that position at all. The loss is counted so it is visible
		// rather than inferred from a model answering about nothing.
		if msg.Role == "tool" {
			if parts, ok := msg.Content.([]types.ContentPart); ok {
				var sb strings.Builder
				for _, part := range parts {
					switch part.Type {
					case "text":
						sb.WriteString(part.Text)
					case "image_url":
						metrics.ParamDroppedTotal.WithLabelValues(p.GetProviderName(), "image_in_tool_result").Inc()
					}
				}
				openaiMsg.Content = sb.String()
				messages = append(messages, openaiMsg)
				continue
			}
		}

		// Handle content (string or multipart)
		switch content := msg.Content.(type) {
		case string:
			openaiMsg.Content = content
		case []types.ContentPart:
			var multiContent []openai.ChatMessagePart
			for _, part := range content {
				switch part.Type {
				case "text":
					multiContent = append(multiContent, openai.ChatMessagePart{
						Type: openai.ChatMessagePartTypeText,
						Text: part.Text,
					})
				case "image_url":
					if part.ImageURL != nil {
						multiContent = append(multiContent, openai.ChatMessagePart{
							Type: openai.ChatMessagePartTypeImageURL,
							ImageURL: &openai.ChatMessageImageURL{
								URL:    part.ImageURL.URL,
								Detail: openai.ImageURLDetail(part.ImageURL.Detail),
							},
						})
					}
				}
			}
			openaiMsg.MultiContent = multiContent
		}

		// Handle tool calls on assistant messages
		if len(msg.ToolCalls) > 0 {
			var toolCalls []openai.ToolCall
			for _, tc := range msg.ToolCalls {
				toolCalls = append(toolCalls, openai.ToolCall{
					ID:   tc.ID,
					Type: openai.ToolType(tc.Type),
					Function: openai.FunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
			openaiMsg.ToolCalls = toolCalls
		}

		messages = append(messages, openaiMsg)
	}

	openaiReq := &openai.ChatCompletionRequest{
		Model:    req.Model,
		Messages: messages,
		Stop:     req.Stop,
		Stream:   req.Stream,
	}

	// Set optional fields.
	//
	// The restricted-era models (gpt-5/5.x/6, o1, o3, o4) take a RESTRICTED
	// parameter set, measured against the vendor 2026-10-06 one parameter at a
	// time: max_tokens is rejected in favour of max_completion_tokens, and
	// top_p / frequency_penalty / presence_penalty / stop are rejected
	// outright, while temperature accepts only its default of 1. Sending any of
	// them is a hard 400 from OpenAI that surfaces to the caller as a 500, so
	// the request must be shaped rather than passed through.
	//
	// Dropping is the only way to serve these at all -- the vendor will not
	// accept the value -- but a silently dropped temperature changes the answer
	// the caller gets, so each drop is COUNTED. A rising
	// aiqg_openai_param_dropped_total is callers asking for determinism or
	// penalties and not getting them, which is otherwise invisible.
	restricted := p.hasRestrictedParams(req.Model)

	if req.Temperature != nil {
		// Only the default is accepted, and the SDK omits the zero value, so an
		// explicit 1 and an absent field are the same request on the wire.
		if !restricted || *req.Temperature == 1 {
			openaiReq.Temperature = *req.Temperature
		} else {
			metrics.ParamDroppedTotal.WithLabelValues(p.GetProviderName(), "temperature").Inc()
		}
	}
	if req.MaxTokens != nil {
		if restricted {
			openaiReq.MaxCompletionTokens = *req.MaxTokens
		} else {
			openaiReq.MaxTokens = *req.MaxTokens
		}
	}
	if req.TopP != nil {
		if !restricted {
			openaiReq.TopP = *req.TopP
		} else {
			metrics.ParamDroppedTotal.WithLabelValues(p.GetProviderName(), "top_p").Inc()
		}
	}
	if req.FrequencyPenalty != nil {
		if !restricted {
			openaiReq.FrequencyPenalty = *req.FrequencyPenalty
		} else {
			metrics.ParamDroppedTotal.WithLabelValues(p.GetProviderName(), "frequency_penalty").Inc()
		}
	}
	if req.PresencePenalty != nil {
		if !restricted {
			openaiReq.PresencePenalty = *req.PresencePenalty
		} else {
			metrics.ParamDroppedTotal.WithLabelValues(p.GetProviderName(), "presence_penalty").Inc()
		}
	}
	if restricted && len(openaiReq.Stop) > 0 {
		openaiReq.Stop = nil
		metrics.ParamDroppedTotal.WithLabelValues(p.GetProviderName(), "stop").Inc()
	}
	if req.Seed != nil {
		openaiReq.Seed = req.Seed
	}

	// Handle functions (legacy)
	if len(req.Functions) > 0 {
		var functions []openai.FunctionDefinition
		for _, f := range req.Functions {
			functions = append(functions, openai.FunctionDefinition{
				Name:        f.Name,
				Description: f.Description,
				Parameters:  f.Parameters,
			})
		}
		openaiReq.Functions = functions
		openaiReq.FunctionCall = req.FunctionCall
	}

	// Handle tools
	if len(req.Tools) > 0 {
		var tools []openai.Tool
		for _, tool := range req.Tools {
			if tool.Type == "function" {
				tools = append(tools, openai.Tool{
					Type: openai.ToolTypeFunction,
					Function: &openai.FunctionDefinition{
						Name:        tool.Function.Name,
						Description: tool.Function.Description,
						Parameters:  tool.Function.Parameters,
					},
				})
			}
		}
		openaiReq.Tools = tools
		openaiReq.ToolChoice = req.ToolChoice
	}

	// Handle response format
	if req.ResponseFormat != nil {
		openaiReq.ResponseFormat = &openai.ChatCompletionResponseFormat{
			Type: openai.ChatCompletionResponseFormatType(req.ResponseFormat.Type),
		}

		// Handle JSON schema (if supported by OpenAI SDK version)
		if req.ResponseFormat.JSONSchema != nil {
			// Note: Some versions of the OpenAI SDK may not support JSONSchema
			// This is a placeholder for when it becomes available
			p.logger.Debug("JSON Schema response format requested but may not be fully supported in current SDK version")
		}
	}

	return openaiReq, nil
}

// convertFromOpenAIResponse converts OpenAI's response to our format
func (p *OpenAIProvider) convertFromOpenAIResponse(resp *openai.ChatCompletionResponse, req *types.ChatRequest) *types.ChatResponse {
	// Convert choices
	var choices []types.Choice
	for _, choice := range resp.Choices {
		ourChoice := types.Choice{
			Index:        choice.Index,
			FinishReason: string(choice.FinishReason),
		}

		// Convert message
		ourChoice.Message = types.Message{
			Role:    choice.Message.Role,
			Content: choice.Message.Content,
		}

		// Convert tool calls if present
		if len(choice.Message.ToolCalls) > 0 {
			var toolCalls []types.ToolCall
			for _, tc := range choice.Message.ToolCalls {
				toolCalls = append(toolCalls, types.ToolCall{
					ID:   tc.ID,
					Type: string(tc.Type),
					Function: types.Function{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
			ourChoice.Message.ToolCalls = toolCalls
		}

		choices = append(choices, ourChoice)
	}

	// Convert usage
	var usage *types.Usage
	if resp.Usage.TotalTokens > 0 {
		usage = &types.Usage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		}
	}

	return &types.ChatResponse{
		ID:                resp.ID,
		Object:            resp.Object,
		Created:           resp.Created,
		Model:             resp.Model,
		Choices:           choices,
		Usage:             usage,
		SystemFingerprint: resp.SystemFingerprint,
	}
}

// convertFromOpenAIChunk converts OpenAI's streaming chunk to our format
func (p *OpenAIProvider) convertFromOpenAIChunk(chunk *openai.ChatCompletionStreamResponse, req *types.ChatRequest) *types.ChatChunk {
	// Convert choices
	var choices []types.ChoiceChunk
	for _, choice := range chunk.Choices {
		ourChoice := types.ChoiceChunk{
			Index:        choice.Index,
			FinishReason: string(choice.FinishReason),
		}

		// Convert delta — create Message for content, role, OR tool calls
		if choice.Delta.Content != "" || choice.Delta.Role != "" || len(choice.Delta.ToolCalls) > 0 {
			ourChoice.Delta = &types.Message{
				Role:    choice.Delta.Role,
				Content: choice.Delta.Content,
			}

			// Handle tool calls in delta (including argument-only fragments)
			if len(choice.Delta.ToolCalls) > 0 {
				var toolCalls []types.ToolCall
				for _, tc := range choice.Delta.ToolCalls {
					toolCall := types.ToolCall{
						ID:   tc.ID,
						Type: string(tc.Type),
						Function: types.Function{
							Name:      tc.Function.Name,
							Arguments: tc.Function.Arguments,
						},
					}
					toolCalls = append(toolCalls, toolCall)
				}
				ourChoice.Delta.ToolCalls = toolCalls
			}
		}

		choices = append(choices, ourChoice)
	}

	// Convert usage
	var usage *types.Usage
	if chunk.Usage != nil && chunk.Usage.TotalTokens > 0 {
		usage = &types.Usage{
			PromptTokens:     chunk.Usage.PromptTokens,
			CompletionTokens: chunk.Usage.CompletionTokens,
			TotalTokens:      chunk.Usage.TotalTokens,
		}
	}

	return &types.ChatChunk{
		ID:                chunk.ID,
		Object:            chunk.Object,
		Created:           chunk.Created,
		Model:             chunk.Model,
		Choices:           choices,
		Usage:             usage,
		SystemFingerprint: chunk.SystemFingerprint,
	}
}

// estimateTokens provides a rough estimate of tokens in the request
func (p *OpenAIProvider) estimateTokens(req *types.ChatRequest) int {
	totalChars := 0

	for _, msg := range req.Messages {
		switch content := msg.Content.(type) {
		case string:
			totalChars += len(content)
		case []types.ContentPart:
			for _, part := range content {
				if part.Type == "text" {
					totalChars += len(part.Text)
				}
				// Images add significant token cost, rough estimate
				if part.Type == "image_url" {
					totalChars += 1000 // Rough image token equivalent
				}
			}
		}

		// Add role and name tokens
		totalChars += len(msg.Role) + len(msg.Name)
	}

	// Add function/tool tokens
	for _, fn := range req.Functions {
		totalChars += len(fn.Name) + len(fn.Description)
	}
	for _, tool := range req.Tools {
		totalChars += len(tool.Function.Name) + len(tool.Function.Description)
	}

	// Rough approximation: 4 chars per token
	return totalChars / 4
}

// getString safely gets string value from pointer
func getString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Ensure OpenAIProvider implements all the interfaces
var _ providers.LLMProvider = (*OpenAIProvider)(nil)
var _ providers.FunctionCallingProvider = (*OpenAIProvider)(nil)
var _ providers.VisionProvider = (*OpenAIProvider)(nil)
var _ providers.StructuredOutputProvider = (*OpenAIProvider)(nil)
var _ providers.BatchProvider = (*OpenAIProvider)(nil)
var _ providers.AssistantProvider = (*OpenAIProvider)(nil)
