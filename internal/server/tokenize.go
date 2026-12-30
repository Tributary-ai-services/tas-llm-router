package server

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/Tributary-ai-services/Gatekeeper/pkg/scan"
	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/tokenvault"
	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// Reversible tokenization for `tokenize` rules (routing-decision.md step 8).
//
// An enforcing bundle's tokenize rule replaces what it matched with a token
// before the vendor call, and the gateway turns that token back into the
// value in the response the caller receives. Everything the gateway keeps or
// passes on (the stream buffer, the response cache, the judge, events, the
// content topic) sees the token: restoring happens at the two places a
// response is written to the caller and nowhere else.
//
// # A value is never sent raw
//
// When a value cannot be tokenized (no key configured, or the vault did not
// take it) it is masked like a `redact` rule would mask it. The caller then
// gets the mask back instead of the value, which is a worse answer and never
// a leak.

// tokenizer mints tokens. A nil *tokenizer tokenizes nothing, so every
// tokenize rule falls back to masking.
type tokenizer struct {
	key   []byte
	vault tokenvault.Vault // nil: tokens are reversible for the request's caller only
	log   *logrus.Logger
}

// newTokenizerFromEnv reads AIQG_TOKENIZE_KEY (required to tokenize at all),
// and AIQG_TOKENIZE_VAULT_URL + AIQG_TOKENIZE_VAULT_API_KEY for the Databunker
// vault (AIQG_TOKENIZE_VAULT_TIMEOUT_MS, default 2000). A vault URL without a
// usable client leaves tokenization off rather than running without the vault
// the operator asked for.
func newTokenizerFromEnv(log *logrus.Logger) *tokenizer {
	key := os.Getenv("AIQG_TOKENIZE_KEY")
	if len(key) < 16 {
		if key != "" && log != nil {
			log.Warn("AIQG_TOKENIZE_KEY is shorter than 16 characters; tokenize rules will mask instead")
		}
		return nil
	}
	t := &tokenizer{key: []byte(key), log: log}
	if u := os.Getenv("AIQG_TOKENIZE_VAULT_URL"); u != "" {
		timeout := 2 * time.Second
		if ms, err := strconv.Atoi(os.Getenv("AIQG_TOKENIZE_VAULT_TIMEOUT_MS")); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
		v, err := tokenvault.NewDatabunker(u, os.Getenv("AIQG_TOKENIZE_VAULT_API_KEY"), timeout)
		if err != nil {
			if log != nil {
				log.WithError(err).Error("Token vault is configured but unusable; tokenize rules will mask instead")
			}
			return nil
		}
		t.vault = v
	}
	if log != nil {
		log.WithField("vault", t.vault != nil).Info("Tokenization enabled for tokenize rules")
	}
	return t
}

// mint returns value → token text for the findings it could tokenize, and the
// reverse map for restoring the response. A finding it could not tokenize is
// absent from both, and the caller masks it.
func (t *tokenizer) mint(ctx context.Context, tenantID string, findings []scan.Finding) (replace map[string]string, restore map[string]string) {
	if t == nil || tenantID == "" || len(findings) == 0 {
		for range findings {
			routermetrics.TokenizedValuesTotal.WithLabelValues("masked").Inc()
		}
		return nil, nil
	}
	replace = map[string]string{}
	restore = map[string]string{}
	for _, f := range findings {
		if f.Value == "" {
			continue // the redaction step refuses the request for this one
		}
		if _, done := replace[f.Value]; done {
			continue
		}
		kind := string(f.PIIType)
		if kind == "" {
			kind = f.PatternID
		}
		id := tokenvault.ID(t.key, tenantID, f.Value)
		if t.vault != nil {
			if err := t.vault.Put(ctx, tenantID, id, kind, f.Value); err != nil {
				routermetrics.TokenizedValuesTotal.WithLabelValues("masked").Inc()
				if t.log != nil {
					// The error text never carries the value (tokenvault).
					t.log.WithError(err).WithField("pattern", f.PatternID).Warn("Token vault did not store a value; masking it instead")
				}
				continue
			}
		}
		tok := tokenvault.Format(kind, id)
		replace[f.Value] = tok
		restore[tok] = f.Value
		routermetrics.TokenizedValuesTotal.WithLabelValues("tokenized").Inc()
	}
	return replace, restore
}

type restorerCtxKey struct{}

func withRestorer(ctx context.Context, r *tokenvault.Restorer) context.Context {
	if r.Empty() {
		return ctx
	}
	return context.WithValue(ctx, restorerCtxKey{}, r)
}

func restorerFrom(ctx context.Context) *tokenvault.Restorer {
	r, _ := ctx.Value(restorerCtxKey{}).(*tokenvault.Restorer)
	return r
}

// restoreMessage returns m with its tokens turned back into values. m is not
// modified.
func restoreMessage(rs *tokenvault.Restorer, m types.Message) types.Message {
	switch v := m.Content.(type) {
	case string:
		m.Content = rs.String(v)
	case []interface{}:
		parts := make([]interface{}, len(v))
		copy(parts, v)
		for i, item := range parts {
			p, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			text, ok := p["text"].(string)
			if !ok {
				continue
			}
			cp := make(map[string]interface{}, len(p))
			for k, val := range p {
				cp[k] = val
			}
			cp["text"] = rs.String(text)
			parts[i] = cp
		}
		m.Content = parts
	}
	if len(m.ToolCalls) > 0 {
		calls := make([]types.ToolCall, len(m.ToolCalls))
		copy(calls, m.ToolCalls)
		for i := range calls {
			calls[i].Function.Arguments = rs.JSONString(calls[i].Function.Arguments)
		}
		m.ToolCalls = calls
	}
	return m
}

// restoreResponse returns a copy of resp for the caller, with the tokens this
// request minted turned back into values. resp itself keeps the tokens: it is
// what the cache, the judge and the event saw.
func restoreResponse(ctx context.Context, resp *types.ChatResponse) *types.ChatResponse {
	rs := restorerFrom(ctx)
	if rs.Empty() || resp == nil {
		return resp
	}
	out := *resp
	out.Choices = make([]types.Choice, len(resp.Choices))
	copy(out.Choices, resp.Choices)
	for i := range out.Choices {
		out.Choices[i].Message = restoreMessage(rs, out.Choices[i].Message)
	}
	return &out
}

// restoringEncoder restores tokens in a stream on its way to the caller. A
// token can be split across deltas, so text that could still become a token
// is held back and released with the next delta, or just before the chunk
// that finishes the choice.
type restoringEncoder struct {
	next streamEncoder
	rs   *tokenvault.Restorer
	text map[int]*tokenvault.Stream // by choice index
	args map[int]*tokenvault.Stream // tool-call arguments, by choice index
	call map[int]string             // id of the call whose arguments are streaming, by choice index
	last *types.ChatChunk           // template for a flush chunk
}

// newRestoringEncoder wraps enc when this request minted tokens.
func newRestoringEncoder(ctx context.Context, enc streamEncoder) streamEncoder {
	rs := restorerFrom(ctx)
	if rs.Empty() {
		return enc
	}
	return &restoringEncoder{next: enc, rs: rs, text: map[int]*tokenvault.Stream{}, args: map[int]*tokenvault.Stream{}, call: map[int]string{}}
}

func (e *restoringEncoder) stream(m map[int]*tokenvault.Stream, idx int, json bool) *tokenvault.Stream {
	st := m[idx]
	if st == nil {
		st = e.rs.Stream(json)
		m[idx] = st
	}
	return st
}

// flush sends what is held for a choice as one more delta of its own.
func (e *restoringEncoder) flush(idx int) {
	text, args := "", ""
	if st := e.text[idx]; st != nil {
		text = st.Flush()
	}
	if st := e.args[idx]; st != nil {
		args = st.Flush()
	}
	if (text == "" && args == "") || e.last == nil {
		return
	}
	d := &types.Message{}
	if text != "" {
		d.Content = text
	}
	if args != "" {
		// No id: a continuation of the call whose arguments were streaming.
		d.ToolCalls = []types.ToolCall{{Function: types.Function{Arguments: args}}}
	}
	c := *e.last
	c.Usage = nil
	c.Choices = []types.ChoiceChunk{{Index: idx, Delta: d}}
	e.next.writeChunk(&c)
}

func (e *restoringEncoder) writeChunk(chunk *types.ChatChunk) {
	out := *chunk
	out.Choices = make([]types.ChoiceChunk, len(chunk.Choices))
	copy(out.Choices, chunk.Choices)
	tmpl := *chunk
	tmpl.Choices = nil
	e.last = &tmpl

	for i := range out.Choices {
		c := &out.Choices[i]
		if c.Delta != nil {
			d := *c.Delta
			if t, ok := d.Content.(string); ok && t != "" {
				d.Content = e.stream(e.text, c.Index, false).Write(t)
			}
			if len(d.ToolCalls) > 0 {
				calls := make([]types.ToolCall, len(d.ToolCalls))
				copy(calls, d.ToolCalls)
				for j := range calls {
					if id := calls[j].ID; id != "" && id != e.call[c.Index] {
						// A new call starts: what was held belongs to the one
						// before. A provider that repeats the id on every delta
						// of one call must not trigger this.
						e.flushArgs(c.Index)
						e.call[c.Index] = id
					}
					if a := calls[j].Function.Arguments; a != "" {
						calls[j].Function.Arguments = e.stream(e.args, c.Index, true).Write(a)
					}
				}
				d.ToolCalls = calls
			}
			c.Delta = &d
		}
		if c.FinishReason != "" {
			e.flush(c.Index)
		}
	}
	e.next.writeChunk(&out)
}

// flushArgs releases held tool-call arguments before the next call begins.
func (e *restoringEncoder) flushArgs(idx int) {
	st := e.args[idx]
	if st == nil || e.last == nil {
		return
	}
	args := st.Flush()
	if args == "" {
		return
	}
	c := *e.last
	c.Usage = nil
	c.Choices = []types.ChoiceChunk{{Index: idx, Delta: &types.Message{
		ToolCalls: []types.ToolCall{{Function: types.Function{Arguments: args}}},
	}}}
	e.next.writeChunk(&c)
}

func (e *restoringEncoder) writeError(err *types.StreamError) { e.next.writeError(err) }

func (e *restoringEncoder) done() {
	// A stream that ended without a finish reason still releases what it held.
	for idx := range e.text {
		e.flush(idx)
	}
	for idx := range e.args {
		e.flush(idx)
	}
	e.next.done()
}

// tokenizeHeader marks a response whose request had values tokenized.
func tokenizeHeader(w http.ResponseWriter, n int) {
	if n > 0 {
		w.Header().Set("X-TAS-Tokenization", "applied")
	}
}

// isTokenize reports whether a rule action is tokenize.
func isTokenize(action string) bool { return strings.EqualFold(strings.TrimSpace(action), "tokenize") }
