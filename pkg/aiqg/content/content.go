// Package content publishes the text of selected AIQG exchanges to a
// dedicated Kafka topic, tas.aiqg.content.v1, for the label worker
// (aiqg-dashboard-be cmd/label-worker, Plan #24 item 1b).
//
// Why a separate topic: the events on tas.aiqg.events.v1 deliberately carry no
// prompt or response text, so nothing downstream of them can run a text check.
// This topic carries the text, for the exchanges a labeling model selects and
// no others, so the checks run in the worker and the gateway stays a proxy.
//
// The one rule this package exists to keep: publishing never makes a request
// wait. Publish hands the message to an asynchronous producer through a bounded
// buffer and returns at once; when the buffer is full the message is dropped
// and counted (aiqg_content_publish_total{outcome="dropped_full"}), never
// queued behind Kafka.
//
// The text is what the vendor received: the gateway's inbound redaction, when
// enabled, has already been applied to it. When redaction is off (the prod
// default since it became log-only) it is the customer's text as sent, the
// same text the LLM-as-judge already forwards to the judge model.
package content

import (
	"strings"
	"time"
	"unicode/utf8"
)

// SchemaVersion is stamped on every message so the worker can refuse a shape
// it does not understand instead of mis-reading it.
const SchemaVersion = "aiqg.content.v1"

// DefaultMaxFieldBytes caps each text field. A translation segment is a few
// hundred bytes; the cap is there so one pathological request cannot hold a
// large slice of the producer's buffer.
const DefaultMaxFieldBytes = 32 << 10

// Message is one completed exchange. Keyed on the topic by ResponseEventID,
// the id the response event carries and /feedback joins on, so the worker's
// signals land on the same row as every other signal for that response.
type Message struct {
	Schema          string `json:"schema"`
	ResponseEventID string `json:"response_event_id"`
	TenantID        string `json:"tenant_id"`
	AIQGAccountID   string `json:"aiqg_account_id,omitempty"`
	SourceApp       string `json:"source_app,omitempty"`
	Vendor          string `json:"vendor,omitempty"`
	Model           string `json:"model,omitempty"`
	// FlowID is the effective flow id stamped on the response event
	// (TAS-Flow-Id, else traceparent trace id, else the linked/anchor flow),
	// so the worker can group a pipeline's exchanges without a join. Empty
	// when the event carries no flow. Additive; the schema name is unchanged.
	FlowID string `json:"flow_id,omitempty"`
	// Labels are the request's TAS-Labels, verbatim. The worker selects the
	// labeling model and its cell from these (use_case, target_locale,
	// content_type, risk).
	Labels map[string]string `json:"labels,omitempty"`
	// System is every system message, joined with newlines.
	System string `json:"system,omitempty"`
	// LastUser is the last user message. The worker extracts the source
	// segment from it with the model's prompt templates (Plan #24 D3); the
	// gateway never interprets it.
	LastUser string `json:"last_user"`
	Output   string `json:"output"`
	// FinishReason as the vendor reported it ("stop", "length", ...).
	FinishReason string `json:"finish_reason,omitempty"`
	Streamed     bool   `json:"streamed,omitempty"`
	// Truncated names the fields cut to MaxFieldBytes. A check must abstain
	// on a truncated field rather than score a fragment.
	Truncated  []string  `json:"truncated,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
}

// Publisher hands a message off without waiting. Publish reports whether the
// message was accepted into the buffer.
type Publisher interface {
	Publish(Message) bool
	Close() error
}

// Selector decides which exchanges are published. v1 selects on the request's
// use_case label by prefix (e.g. "loc."), which is how the ev-localization
// pack and a customer's translation pipeline mark their traffic. Track B
// replaces this with each labeling model's Source definition.
type Selector struct {
	UseCasePrefixes []string
}

// Selects reports whether labels mark an exchange a model wants. An empty
// selector selects nothing, so turning the publisher on without choosing any
// traffic publishes no text.
func (s Selector) Selects(labels map[string]string) bool {
	uc := labels["use_case"]
	if uc == "" {
		return false
	}
	for _, p := range s.UseCasePrefixes {
		if p != "" && strings.HasPrefix(uc, p) {
			return true
		}
	}
	return false
}

// Cap trims the text fields to max bytes (on a UTF-8 boundary) and records
// which were cut. max <= 0 uses DefaultMaxFieldBytes.
func (m *Message) Cap(max int) {
	if max <= 0 {
		max = DefaultMaxFieldBytes
	}
	cut := func(name string, s *string) {
		if len(*s) <= max {
			return
		}
		n := max
		for n > 0 && !utf8.RuneStart((*s)[n]) {
			n--
		}
		*s = (*s)[:n]
		m.Truncated = append(m.Truncated, name)
	}
	cut("system", &m.System)
	cut("last_user", &m.LastUser)
	cut("output", &m.Output)
}
