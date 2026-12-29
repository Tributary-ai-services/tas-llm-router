package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Tributary-ai-services/Gatekeeper/pkg/scan"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/tokenvault"
	"github.com/tributary-ai/llm-router-waf/internal/types"
)

type memVault struct {
	put  map[string]string
	fail map[string]bool // values the vault refuses
}

func (v *memVault) Put(_ context.Context, tenantID, id, _, value string) error {
	if v.fail[value] {
		return errors.New("vault down")
	}
	v.put[tenantID+"."+id] = value
	return nil
}

func (v *memVault) Get(_ context.Context, tenantID, id string) (string, bool, error) {
	val, ok := v.put[tenantID+"."+id]
	return val, ok, nil
}

func valued(pattern string, pii scan.PIIType, value string) scan.Finding {
	return scan.Finding{PatternID: pattern, PIIType: pii, Value: value}
}

func testTokenizer(v tokenvault.Vault) *tokenizer {
	return &tokenizer{key: []byte("0123456789abcdef-test-key"), vault: v}
}

func TestTokenizeRulesAreSplitFromRedactRules(t *testing.T) {
	rules := map[string]string{"pii-email": "tokenize", "pii-phone": "redact", "pii-ssn": "log", "cred": "block"}
	ctx := middleware.WithResolvedEnforcementForTest(context.Background(), resilience.ModeEnforce, rules)
	red, tok := policyRedactFindings(ctx, findings("pii-email", "pii-phone", "pii-ssn", "unruled"))
	require.Len(t, red, 1)
	require.Len(t, tok, 1)
	assert.Equal(t, "pii-phone", red[0].PatternID)
	assert.Equal(t, "pii-email", tok[0].PatternID)

	// A tokenize rule counts as acting on the request, like redact.
	d := decideEnforcement(ctx, findings("pii-email"))
	assert.Equal(t, resilience.OutcomeRedacted, d.Outcome)

	// Observe mode tokenizes nothing.
	obs := middleware.WithResolvedEnforcementForTest(context.Background(), resilience.ModeObserve, rules)
	red, tok = policyRedactFindings(obs, findings("pii-email", "pii-phone"))
	assert.Empty(t, red)
	assert.Empty(t, tok)
}

func TestMint_TokensAreStableStoredAndReversible(t *testing.T) {
	v := &memVault{put: map[string]string{}}
	tk := testTokenizer(v)
	fs := []scan.Finding{
		valued("pii-email", scan.PIITypeEmail, "alice@example.com"),
		valued("pii-email", scan.PIITypeEmail, "alice@example.com"), // twice in the prompt
		valued("pii-ssn", scan.PIITypeSSN, "123-45-6789"),
	}
	replace, restore := tk.mint(context.Background(), "tenant-1", fs)
	require.Len(t, replace, 2)
	require.Len(t, restore, 2)
	tok := replace["alice@example.com"]
	assert.Equal(t, "alice@example.com", restore[tok])
	assert.NotContains(t, tok, "alice")
	assert.Len(t, v.put, 2, "each value is stored once")

	again, _ := tk.mint(context.Background(), "tenant-1", fs[:1])
	assert.Equal(t, tok, again["alice@example.com"], "the same value must be the same token on every request")
	other, _ := tk.mint(context.Background(), "tenant-2", fs[:1])
	assert.NotEqual(t, tok, other["alice@example.com"], "tenants must not share tokens")
}

// A value the vault did not take is not tokenized, so the caller masks it. It
// is never left for the request to carry raw.
func TestMint_VaultFailureLeavesTheValueForMasking(t *testing.T) {
	v := &memVault{put: map[string]string{}, fail: map[string]bool{"123-45-6789": true}}
	replace, restore := testTokenizer(v).mint(context.Background(), "tenant-1", []scan.Finding{
		valued("pii-email", scan.PIITypeEmail, "alice@example.com"),
		valued("pii-ssn", scan.PIITypeSSN, "123-45-6789"),
	})
	assert.Contains(t, replace, "alice@example.com")
	assert.NotContains(t, replace, "123-45-6789")
	assert.Len(t, restore, 1)
}

func TestMint_OffOrNoTenantTokenizesNothing(t *testing.T) {
	fs := []scan.Finding{valued("pii-email", scan.PIITypeEmail, "alice@example.com")}
	var off *tokenizer
	replace, restore := off.mint(context.Background(), "tenant-1", fs)
	assert.Empty(t, replace)
	assert.Empty(t, restore)
	replace, _ = testTokenizer(nil).mint(context.Background(), "", fs)
	assert.Empty(t, replace, "a token must be scoped to a tenant")

	// No vault: tokens are still minted, for this request's caller.
	replace, restore = testTokenizer(nil).mint(context.Background(), "tenant-1", fs)
	assert.Len(t, replace, 1)
	assert.Len(t, restore, 1)
}

func TestNewTokenizerFromEnv(t *testing.T) {
	t.Setenv("AIQG_TOKENIZE_KEY", "")
	assert.Nil(t, newTokenizerFromEnv(nil))
	t.Setenv("AIQG_TOKENIZE_KEY", "short")
	assert.Nil(t, newTokenizerFromEnv(nil))
	t.Setenv("AIQG_TOKENIZE_KEY", "0123456789abcdef-long-enough")
	tk := newTokenizerFromEnv(nil)
	require.NotNil(t, tk)
	assert.Nil(t, tk.vault)
	// A vault that was asked for and cannot be built turns tokenization off.
	t.Setenv("AIQG_TOKENIZE_VAULT_URL", "http://databunker:3000")
	t.Setenv("AIQG_TOKENIZE_VAULT_API_KEY", "")
	assert.Nil(t, newTokenizerFromEnv(nil))
	t.Setenv("AIQG_TOKENIZE_VAULT_API_KEY", "root")
	tk = newTokenizerFromEnv(nil)
	require.NotNil(t, tk)
	assert.NotNil(t, tk.vault)
}

func restoreCtx(t *testing.T) (context.Context, string, string) {
	t.Helper()
	replace, restore := testTokenizer(nil).mint(context.Background(), "tenant-1", []scan.Finding{
		valued("pii-email", scan.PIITypeEmail, "alice@example.com"),
	})
	tok := replace["alice@example.com"]
	return withRestorer(context.Background(), tokenvault.NewRestorer(restore)), tok, "alice@example.com"
}

func TestRestoreResponse_CallerGetsValuesAndTheOriginalKeepsTokens(t *testing.T) {
	ctx, tok, val := restoreCtx(t)
	resp := &types.ChatResponse{Choices: []types.Choice{{Message: types.Message{
		Role:    "assistant",
		Content: "I will write to " + tok,
		ToolCalls: []types.ToolCall{{ID: "c1", Function: types.Function{
			Name: "send_email", Arguments: `{"to":"` + tok + `"}`,
		}}},
	}}}}
	out := restoreResponse(ctx, resp)
	assert.Equal(t, "I will write to "+val, out.Choices[0].Message.Content)
	assert.Equal(t, `{"to":"`+val+`"}`, out.Choices[0].Message.ToolCalls[0].Function.Arguments)
	// What the cache, the judge and the event hold is unchanged.
	assert.Equal(t, "I will write to "+tok, resp.Choices[0].Message.Content)
	assert.Equal(t, `{"to":"`+tok+`"}`, resp.Choices[0].Message.ToolCalls[0].Function.Arguments)

	// No tokens minted: the same response, untouched.
	assert.Same(t, resp, restoreResponse(context.Background(), resp))
}

type recEncoder struct {
	chunks []*types.ChatChunk
	ended  bool
}

func (e *recEncoder) writeChunk(c *types.ChatChunk) { e.chunks = append(e.chunks, c) }
func (e *recEncoder) writeError(*types.StreamError) {}
func (e *recEncoder) done()                         { e.ended = true }
func (e *recEncoder) text() string {
	var b strings.Builder
	for _, c := range e.chunks {
		for _, ch := range c.Choices {
			if ch.Delta != nil {
				if s, ok := ch.Delta.Content.(string); ok {
					b.WriteString(s)
				}
			}
		}
	}
	return b.String()
}
func (e *recEncoder) args() string {
	var b strings.Builder
	for _, c := range e.chunks {
		for _, ch := range c.Choices {
			if ch.Delta != nil {
				for _, tc := range ch.Delta.ToolCalls {
					b.WriteString(tc.Function.Arguments)
				}
			}
		}
	}
	return b.String()
}

func tokTextChunk(s, finish string) *types.ChatChunk {
	c := types.ChoiceChunk{FinishReason: finish}
	if s != "" {
		c.Delta = &types.Message{Content: s}
	}
	return &types.ChatChunk{ID: "x", Model: "m", Choices: []types.ChoiceChunk{c}}
}

// A token split across deltas reaches the caller as the value, whole, before
// the chunk that finishes the choice.
func TestRestoringEncoder_TextSplitAcrossDeltas(t *testing.T) {
	ctx, tok, val := restoreCtx(t)
	for cut := 1; cut < len(tok); cut++ {
		rec := &recEncoder{}
		enc := newRestoringEncoder(ctx, rec)
		in := []*types.ChatChunk{tokTextChunk("Write to "+tok[:cut], ""), tokTextChunk(tok[cut:]+" today", ""), tokTextChunk("", "stop")}
		for _, c := range in {
			enc.writeChunk(c)
		}
		enc.done()
		require.Equal(t, "Write to "+val+" today", rec.text(), "cut at %d", cut)
		assert.True(t, rec.ended)
		last := rec.chunks[len(rec.chunks)-1]
		assert.Equal(t, "stop", last.Choices[0].FinishReason, "the finish chunk must stay last")
		// The provider's chunks are not modified: the stream buffer keeps tokens.
		assert.Equal(t, "Write to "+tok[:cut], in[0].Choices[0].Delta.Content)
	}
}

func TestRestoringEncoder_HeldTextIsReleasedBeforeTheFinish(t *testing.T) {
	ctx, tok, _ := restoreCtx(t)
	rec := &recEncoder{}
	enc := newRestoringEncoder(ctx, rec)
	enc.writeChunk(tokTextChunk("cut off "+tok[:10], ""))
	enc.writeChunk(tokTextChunk("", "length"))
	enc.done()
	assert.Equal(t, "cut off "+tok[:10], rec.text())
	assert.Equal(t, "length", rec.chunks[len(rec.chunks)-1].Choices[0].FinishReason)
}

func TestRestoringEncoder_ToolCallArguments(t *testing.T) {
	ctx, tok, val := restoreCtx(t)
	rec := &recEncoder{}
	enc := newRestoringEncoder(ctx, rec)
	args := `{"to":"` + tok + `","cc":"` + tok + `"}`
	call := func(id, a string) *types.ChatChunk {
		return &types.ChatChunk{ID: "x", Choices: []types.ChoiceChunk{{Delta: &types.Message{
			ToolCalls: []types.ToolCall{{ID: id, Function: types.Function{Arguments: a}}},
		}}}}
	}
	enc.writeChunk(call("c1", args[:12]))
	enc.writeChunk(call("", args[12:40]))
	enc.writeChunk(call("", args[40:]))
	enc.writeChunk(tokTextChunk("", "tool_calls"))
	enc.done()
	assert.Equal(t, `{"to":"`+val+`","cc":"`+val+`"}`, rec.args())

	// A provider that repeats the call id on every delta, then a second call.
	rec = &recEncoder{}
	enc = newRestoringEncoder(ctx, rec)
	enc.writeChunk(call("c1", args[:12]))
	enc.writeChunk(call("c1", args[12:]))
	enc.writeChunk(call("c2", args[:20]))
	enc.writeChunk(call("c2", args[20:]))
	enc.writeChunk(tokTextChunk("", "tool_calls"))
	enc.done()
	want := `{"to":"` + val + `","cc":"` + val + `"}`
	assert.Equal(t, want+want, rec.args())
}

func TestRestoringEncoder_NotWrappedWithoutTokens(t *testing.T) {
	rec := &recEncoder{}
	assert.Same(t, streamEncoder(rec), newRestoringEncoder(context.Background(), rec))
}
