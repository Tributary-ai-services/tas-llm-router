// Package tokenvault is reversible tokenization for policy rules whose action
// is `tokenize` (routing-decision.md step 8).
//
// A matched value is replaced by a token before the request reaches the
// vendor, so the model never sees it, and the token is turned back into the
// value in the response the caller receives. Everything the gateway keeps
// (events, the response cache, judge input, the content topic) holds the
// token, never the value.
//
// # Tokens are deterministic
//
// A token is derived from the tenant and the value with a keyed hash, so the
// same value is the same token on every request and every replica. That keeps
// vendor prompt caching and the response cache working (a per-call token would
// change the prompt bytes on every call), and it lets a later turn that quotes
// an earlier answer line up. The key keeps the token from being a plain hash
// of the value, which could be reversed by guessing.
//
// # The vault
//
// The response is restored from the tokens minted for that same request, which
// needs no lookup. The vault is what makes a token reversible afterwards, for
// content the gateway stored: it holds token → value, written before the token
// is used. With no vault configured, tokens are reversible for the caller of
// that request only.
package tokenvault

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// Vault stores token → value.
type Vault interface {
	// Put stores the value under the token. Storing the same token again is
	// not an error.
	Put(ctx context.Context, tenantID, tokenID, kind, value string) error
	// Get returns the value stored under the token.
	Get(ctx context.Context, tenantID, tokenID string) (value string, found bool, err error)
}

// idLen is the number of hex digits in a token id: 64 bits of the keyed hash.
const idLen = 16

// tokenRE matches a token as it appears in text: [kind:tk<16 hex>].
var tokenRE = regexp.MustCompile(`\[[a-z_]{1,24}:tk[0-9a-f]{16}\]`)

// maxTokenLen is the longest text a token can occupy.
const maxTokenLen = 1 + 24 + 1 + 2 + idLen + 1

// ID is the token id for a value in a tenant.
func ID(key []byte, tenantID, value string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(tenantID))
	m.Write([]byte{0})
	m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil))[:idLen]
}

// Format renders a token for embedding in text. kind says what the value was
// ("email", "ssn"), so the model can still reason about its type.
func Format(kind, id string) string {
	return "[" + cleanKind(kind) + ":tk" + id + "]"
}

// cleanKind reduces a kind to the characters a token may carry.
func cleanKind(kind string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(kind) {
		switch {
		case r >= 'a' && r <= 'z', r == '_':
			b.WriteRune(r)
		case r == '-' || r == ' ':
			b.WriteByte('_')
		}
		if b.Len() == 24 {
			break
		}
	}
	if b.Len() == 0 {
		return "pii"
	}
	return b.String()
}

// Restorer turns the tokens minted for one request back into their values.
// The zero value and a nil *Restorer restore nothing.
type Restorer struct {
	values map[string]string // token text → value
}

// NewRestorer returns a restorer for token text → value.
func NewRestorer(values map[string]string) *Restorer {
	if len(values) == 0 {
		return nil
	}
	return &Restorer{values: values}
}

// Empty reports whether there is nothing to restore.
func (r *Restorer) Empty() bool { return r == nil || len(r.values) == 0 }

// String replaces every known token in s. A token this request did not mint
// is left as it is.
func (r *Restorer) String(s string) string {
	if r.Empty() || !strings.Contains(s, ":tk") {
		return s
	}
	return tokenRE.ReplaceAllStringFunc(s, func(tok string) string {
		if v, ok := r.values[tok]; ok {
			return v
		}
		return tok
	})
}

// JSONString is String for text that sits inside a JSON string literal (tool
// call arguments): the value is escaped so the document stays valid.
func (r *Restorer) JSONString(s string) string {
	if r.Empty() || !strings.Contains(s, ":tk") {
		return s
	}
	return tokenRE.ReplaceAllStringFunc(s, func(tok string) string {
		if v, ok := r.values[tok]; ok {
			return jsonEscape(v)
		}
		return tok
	})
}

// Stream restores text that arrives in pieces. A token can be split across
// pieces, so Stream holds back a tail that could still become a token and
// releases it with the next piece or at Flush.
type Stream struct {
	r    *Restorer
	json bool
	held string
}

// Stream returns a restorer for one stream of text. With json set, values are
// escaped for a JSON string literal.
func (r *Restorer) Stream(json bool) *Stream { return &Stream{r: r, json: json} }

// Write takes the next piece and returns the text that is safe to send.
func (st *Stream) Write(piece string) string {
	if st == nil || st.r.Empty() {
		return piece
	}
	s := st.held + piece
	cut := holdFrom(s)
	st.held = s[cut:]
	return st.restore(s[:cut])
}

// Flush returns whatever was held back. Call it when the stream ends.
func (st *Stream) Flush() string {
	if st == nil || st.held == "" {
		return ""
	}
	s := st.held
	st.held = ""
	return st.restore(s)
}

func (st *Stream) restore(s string) string {
	if st.json {
		return st.r.JSONString(s)
	}
	return st.r.String(s)
}

// holdFrom returns the index from which s must be held back: the start of a
// trailing "[" run that is still a possible, unfinished token. len(s) when
// nothing needs holding.
func holdFrom(s string) int {
	from := len(s) - maxTokenLen
	if from < 0 {
		from = 0
	}
	i := strings.LastIndexByte(s[from:], '[')
	if i < 0 {
		return len(s)
	}
	i += from
	if couldBecomeToken(s[i:]) {
		return i
	}
	return len(s)
}

// couldBecomeToken reports whether t, which starts with "[", is a proper
// prefix of some token.
func couldBecomeToken(t string) bool {
	if len(t) >= maxTokenLen {
		return false
	}
	i := 1
	// kind
	k := 0
	for i < len(t) && (t[i] >= 'a' && t[i] <= 'z' || t[i] == '_') {
		i++
		k++
	}
	if i == len(t) {
		return k <= 24
	}
	if k == 0 || k > 24 || t[i] != ':' {
		return false
	}
	i++
	for _, c := range []byte("tk") {
		if i == len(t) {
			return true
		}
		if t[i] != c {
			return false
		}
		i++
	}
	h := 0
	for i < len(t) && (t[i] >= '0' && t[i] <= '9' || t[i] >= 'a' && t[i] <= 'f') {
		i++
		h++
	}
	if i == len(t) {
		return h <= idLen
	}
	// A complete token ends in "]" and is not held; anything else is not one.
	return false
}

func jsonEscape(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte("0123456789abcdef"[r>>4])
				b.WriteByte("0123456789abcdef"[r&0xf])
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}
