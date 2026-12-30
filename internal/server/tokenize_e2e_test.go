package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tributary-ai/llm-router-waf/internal/gatekeeper"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/tokenvault"
	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// The whole request path, with the real scanner: what the vendor receives and
// what the caller gets back, for each rule action in an enforcing bundle.

// echoProvider answers with the last user message it was sent, so a test can
// see both what reached the "vendor" and what came back through the gateway.
type echoProvider struct {
	*scriptProvider
	emu  sync.Mutex
	seen []string
}

func (p *echoProvider) lastUser(req *types.ChatRequest) string {
	text := ""
	for _, m := range req.Messages {
		if s, ok := m.Content.(string); ok && m.Role == "user" {
			text = s
		}
	}
	p.emu.Lock()
	p.seen = append(p.seen, text)
	p.emu.Unlock()
	return text
}

func (p *echoProvider) got() string {
	p.emu.Lock()
	defer p.emu.Unlock()
	if len(p.seen) == 0 {
		return ""
	}
	return p.seen[len(p.seen)-1]
}

func (p *echoProvider) ChatCompletion(_ context.Context, req *types.ChatRequest) (*types.ChatResponse, error) {
	text := p.lastUser(req)
	return &types.ChatResponse{
		ID: "r", Object: "chat.completion", Model: req.Model,
		Choices: []types.Choice{{Message: types.Message{Role: "assistant", Content: "You said: " + text}, FinishReason: "stop"}},
	}, nil
}

// StreamCompletion sends the echo three bytes at a time, so every token is
// split across deltas.
func (p *echoProvider) StreamCompletion(_ context.Context, req *types.ChatRequest) (<-chan *types.ChatChunk, error) {
	text := "You said: " + p.lastUser(req)
	ch := make(chan *types.ChatChunk, len(text)+2)
	for i := 0; i < len(text); i += 3 {
		end := i + 3
		if end > len(text) {
			end = len(text)
		}
		ch <- &types.ChatChunk{ID: "r", Model: req.Model, Choices: []types.ChoiceChunk{{Delta: &types.Message{Content: text[i:end]}}}}
	}
	ch <- &types.ChatChunk{ID: "r", Model: req.Model, Choices: []types.ChoiceChunk{{FinishReason: "stop"}}}
	close(ch)
	return ch, nil
}

const (
	e2eEmail  = "alice.tester@example.com"
	e2ePrompt = "Please write to " + e2eEmail + " about the order."
)

type e2eRig struct {
	s    *Server
	echo *echoProvider
	// emailPattern is the pattern id the scanner gives an e-mail address.
	emailPattern string
}

func newE2ERig(t *testing.T) *e2eRig {
	t.Helper()
	lg := logrus.New()
	lg.SetLevel(logrus.PanicLevel)
	echo := &echoProvider{scriptProvider: &scriptProvider{name: "primary", models: []types.ModelInfo{{Name: "small", MaxContextWindow: 100000}}}}
	r := routing.NewRouter(lg)
	r.RegisterProvider("primary", echo)

	cfg := gatekeeper.DefaultConfig()
	cfg.Inbound.Enabled = true
	cfg.Inbound.BlockOnCritical = false
	cfg.Redaction.Enabled = false // the gateway-wide switch is off, as on the strict gateway
	cfg.Redaction.Strategy = "replace"
	gk, err := gatekeeper.New(cfg, lg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gk.Close() })

	// Ask the scanner what it calls an e-mail address rather than assume.
	res, err := gk.ScanMessages(context.Background(), []types.Message{{Role: "user", Content: e2ePrompt}},
		gatekeeper.ScanMeta{TenantID: "tenant-1", RequestID: "probe", Source: "llm_input"})
	require.NoError(t, err)
	pattern := ""
	for _, f := range res.ScanResult.Findings {
		if f.Value == e2eEmail {
			pattern = f.PatternID
		}
	}
	require.NotEmpty(t, pattern, "the scanner must find the e-mail address: %+v", res.ScanResult.Findings)

	s := &Server{logger: lg, router: r, gatekeeper: gk, gatekeeperConfig: &cfg}
	return &e2eRig{s: s, echo: echo, emailPattern: strings.ToLower(pattern)}
}

func (rig *e2eRig) ctx(mode resilience.Mode, action string) context.Context {
	ctx := middleware.WithResolvedEnforcementForTest(context.Background(), mode, map[string]string{rig.emailPattern: action})
	ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
	return middleware.WithRouting(ctx, middleware.NewRouting())
}

func e2eBody(stream bool) string {
	b, _ := json.Marshal(map[string]interface{}{
		"model": "small", "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": e2ePrompt}},
	})
	return string(b)
}

// callerText is the assistant text the caller received, buffered or streamed.
func callerText(t *testing.T, body string, stream bool) string {
	t.Helper()
	if !stream {
		var resp types.ChatResponse
		require.NoError(t, json.Unmarshal([]byte(body), &resp), body)
		require.NotEmpty(t, resp.Choices, body)
		s, _ := resp.Choices[0].Message.Content.(string)
		return s
	}
	var out strings.Builder
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if line == "" || line == "[DONE]" || !strings.HasPrefix(line, "{") {
			continue
		}
		var c types.ChatChunk
		if json.Unmarshal([]byte(line), &c) != nil {
			continue
		}
		for _, ch := range c.Choices {
			if ch.Delta != nil {
				if s, ok := ch.Delta.Content.(string); ok {
					out.WriteString(s)
				}
			}
		}
	}
	return out.String()
}

func TestE2E_TokenizeRule_VendorSeesATokenAndTheCallerGetsTheValueBack(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "buffered", true: "stream"}[stream], func(t *testing.T) {
			rig := newE2ERig(t)
			vault := &memVault{put: map[string]string{}}
			rig.s.tokenizer = testTokenizer(vault)

			rec := serve(t, rig.s, rig.ctx(resilience.ModeEnforce, "tokenize"), e2eBody(stream))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			sent := rig.echo.got()
			assert.NotContains(t, sent, e2eEmail, "the vendor must not receive the value")
			t.Logf("vendor received: %q", sent)
			assert.Contains(t, sent, ":tk", "the vendor receives a token: %q", sent)
			assert.Equal(t, "applied", rec.Header().Get("X-TAS-Tokenization"))

			got := callerText(t, rec.Body.String(), stream)
			assert.Equal(t, "You said: "+e2ePrompt, got, "the caller gets the value back, whole")
			assert.NotContains(t, rec.Body.String(), ":tk", "no token reaches the caller")

			require.Len(t, vault.put, 1, "the value is in the vault")
			for _, v := range vault.put {
				assert.Equal(t, e2eEmail, v)
			}
		})
	}
}

func TestE2E_RedactRule_MasksOnlyWithTheGatewaySwitchOff(t *testing.T) {
	rig := newE2ERig(t)
	rec := serve(t, rig.s, rig.ctx(resilience.ModeEnforce, "redact"), e2eBody(false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rig.echo.got(), e2eEmail, "a redact rule masks its match with the gateway-wide switch off")
	assert.NotContains(t, rec.Body.String(), e2eEmail, "a masked value does not come back")
	assert.Equal(t, "applied", rec.Header().Get("X-TAS-Redaction"))
	assert.Empty(t, rec.Header().Get("X-TAS-Tokenization"))
}

// No key configured: a tokenize rule masks. The value is never sent raw.
func TestE2E_TokenizeRule_WithoutAKeyMasks(t *testing.T) {
	rig := newE2ERig(t)
	rec := serve(t, rig.s, rig.ctx(resilience.ModeEnforce, "tokenize"), e2eBody(false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rig.echo.got(), e2eEmail)
	assert.NotContains(t, rig.echo.got(), ":tk")
	assert.Empty(t, rec.Header().Get("X-TAS-Tokenization"))
}

func TestE2E_ObserveAndLog_ChangeNothing(t *testing.T) {
	for name, c := range map[string]struct {
		mode   resilience.Mode
		action string
	}{
		"observe tokenize": {resilience.ModeObserve, "tokenize"},
		"observe redact":   {resilience.ModeObserve, "redact"},
		"enforce log":      {resilience.ModeEnforce, "log"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newE2ERig(t)
			rig.s.tokenizer = testTokenizer(nil)
			rec := serve(t, rig.s, rig.ctx(c.mode, c.action), e2eBody(false))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, e2ePrompt, rig.echo.got(), "the request must reach the vendor unchanged")
			assert.Empty(t, rec.Header().Get("X-TAS-Redaction"))
		})
	}
}

func TestE2E_BlockRule_RefusesWithoutNamingTheValue(t *testing.T) {
	rig := newE2ERig(t)
	rec := serve(t, rig.s, rig.ctx(resilience.ModeEnforce, "block"), e2eBody(false))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "blocked by policy")
	assert.NotContains(t, rec.Body.String(), e2eEmail)
	assert.Equal(t, 0, len(rig.echo.seen), "a blocked request never reaches the vendor")
}

// The same round trip with a real Databunker as the vault. Skipped unless
// TOKENVAULT_TEST_DATABUNKER_URL and TOKENVAULT_TEST_DATABUNKER_TOKEN are set.
func TestE2E_TokenizeRule_RealVault(t *testing.T) {
	base, token := os.Getenv("TOKENVAULT_TEST_DATABUNKER_URL"), os.Getenv("TOKENVAULT_TEST_DATABUNKER_TOKEN")
	if base == "" || token == "" {
		t.Skip("TOKENVAULT_TEST_DATABUNKER_URL / _TOKEN not set")
	}
	vault, err := tokenvault.NewDatabunker(base, token, 5*time.Second)
	require.NoError(t, err)
	rig := newE2ERig(t)
	rig.s.tokenizer = testTokenizer(vault)

	rec := serve(t, rig.s, rig.ctx(resilience.ModeEnforce, "tokenize"), e2eBody(true))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sent := rig.echo.got()
	assert.NotContains(t, sent, e2eEmail)
	assert.Equal(t, "You said: "+e2ePrompt, callerText(t, rec.Body.String(), true))

	// The token the vendor saw is in the vault, under this tenant.
	i := strings.Index(sent, ":tk")
	require.Greater(t, i, 0, sent)
	id := sent[i+3 : i+3+16]
	got, found, err := vault.Get(context.Background(), "tenant-1", id)
	require.NoError(t, err)
	require.True(t, found, "the token the vendor received must be in the vault")
	assert.Equal(t, e2eEmail, got)
}

// messagesProvider records every message the vendor is sent, as JSON.
type messagesProvider struct {
	*echoProvider
	sent string
}

func (p *messagesProvider) ChatCompletion(ctx context.Context, req *types.ChatRequest) (*types.ChatResponse, error) {
	b, err := json.Marshal(req.Messages)
	if err != nil {
		return nil, err
	}
	p.sent = string(b)
	return p.echoProvider.ChatCompletion(ctx, req)
}

// The caller's copy of an earlier answer holds the restored value, in its text
// and in its tool-call arguments. When the caller sends it back as history the
// vendor must not receive the value.
func TestE2E_ReplacedValueInHistoryNeverReachesTheVendor(t *testing.T) {
	user := map[string]interface{}{"role": "user", "content": e2ePrompt}
	next := map[string]interface{}{"role": "user", "content": "thanks"}
	call := map[string]interface{}{"role": "assistant", "content": "", "tool_calls": []map[string]interface{}{{
		"id": "c1", "type": "function",
		"function": map[string]string{"name": "send_mail", "arguments": `{"to":"` + e2eEmail + `"}`},
	}}}
	result := map[string]interface{}{"role": "tool", "tool_call_id": "c1", "content": "sent"}
	answer := map[string]interface{}{"role": "assistant", "content": "I wrote to " + e2eEmail + "."}

	for name, history := range map[string][]map[string]interface{}{
		"tool call arguments":                    {user, call, result, next},
		"tool call arguments, user turn trimmed": {call, result, next},
		"assistant text":                         {user, answer, next},
		"assistant text, user turn trimmed":      {answer, next},
	} {
		for _, action := range []string{"tokenize", "redact"} {
			t.Run(action+"/"+name, func(t *testing.T) {
				rig := newE2ERig(t)
				rig.s.tokenizer = testTokenizer(nil)
				vendor := &messagesProvider{echoProvider: rig.echo}
				rig.s.router.RegisterProvider("primary", vendor)
				body, err := json.Marshal(map[string]interface{}{"model": "small", "messages": history})
				require.NoError(t, err)

				rec := serve(t, rig.s, rig.ctx(resilience.ModeEnforce, action), string(body))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.NotEmpty(t, vendor.sent)
				assert.NotContains(t, vendor.sent, e2eEmail)
			})
		}
	}
}
