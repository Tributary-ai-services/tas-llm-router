// Package workloadfx stamps the structural workload features on the AIQG
// response event: data.workload_features (aether-shared
// data-models/aiqg/model-selection-lab.md §10a, phase D1).
//
// aiqg-dashboard-be classifies each event into a seed workload class at read
// time from these features, which is what gives a class segment on Lab ▸ Model
// selection a Live column. The gateway does not classify: it records the
// shape, and the class space stays one shared module (go-aiqg-workload) read
// by one consumer.
//
// The rules it is built under, each enforced here or by a test:
//
//   - Off the request path. Capture runs inline but only copies message
//     headers (role and a string or part slice, no text is copied); the
//     scanning and the vector are built by Build in the middleware's deferred
//     emit, after the handler has written the response.
//   - No text on the event. Only counts, buckets, flags, ratios and called
//     tool names (go-aiqg-workload EventFeatures; TestFeaturesCarryNoText).
//   - Bounded. The retrieval-marker scan reads at most MaxScanBytes of text,
//     and Build has a wall-time budget. A panic or an overrun is a strike;
//     MaxStrikes consecutive strikes switch the stamper off for the life of the
//     process (aiqg_workload_features_tripped=1), as sdlctag does.
//   - Fail-open. Build returns nil rather than an error, and a nil means the
//     event simply carries no workload_features, which the reader counts as
//     "not classified", never as a class.
//   - On by default (AIQG_WORKLOAD_FEATURES_ENABLED=false turns it off): it
//     changes nothing a request does, and without it no class has live
//     evidence.
package workloadfx

import (
	"runtime/debug"
	"sync/atomic"
	"time"

	workload "github.com/Tributary-ai-services/aether-shared/go-aiqg-workload"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
)

const (
	// DefaultBudget is Build's wall-time budget. Build runs after the
	// response is written, so this bounds the deferred emit, not the request.
	// BenchmarkBuild measures a 64 KiB scan at well under 1 ms, so 2 ms
	// leaves room for a slow pod without striking on every GC pause.
	DefaultBudget = 2 * time.Millisecond
	// DefaultMaxStrikes is how many CONSECUTIVE panics or overruns trip the
	// stamper off. A success resets the count.
	DefaultMaxStrikes = 3
	// DefaultMaxScanBytes caps the text the retrieval-marker scan reads.
	DefaultMaxScanBytes = workload.DefaultMaxScanBytes
)

// Outcome label values for metrics.WorkloadFeaturesTotal.
const (
	OutcomeStamped    = "stamped"
	OutcomePanic      = "panic"
	OutcomeOverBudget = "over_budget"
)

// Config is the switch set. The zero value is ON with the defaults.
type Config struct {
	// Disabled turns stamping off (env AIQG_WORKLOAD_FEATURES_ENABLED=false).
	Disabled     bool
	Budget       time.Duration
	MaxStrikes   int
	MaxScanBytes int
}

// Stamper applies Config. A nil *Stamper is valid and always off.
type Stamper struct {
	budget       time.Duration
	maxStrikes   int32
	maxScanBytes int
	log          *logrus.Logger

	strikes atomic.Int32
	tripped atomic.Bool

	// extract is workload.ExtractEvent; a seam so tests can inject a panic or
	// a slow extractor.
	extract func(workload.Observation, workload.EventOptions) workload.EventFeatures
	now     func() time.Time
}

// New returns a Stamper, or nil when cfg is disabled.
func New(cfg Config, log *logrus.Logger) *Stamper {
	if cfg.Disabled {
		return nil
	}
	s := &Stamper{
		budget:       cfg.Budget,
		maxStrikes:   int32(cfg.MaxStrikes),
		maxScanBytes: cfg.MaxScanBytes,
		log:          log,
		extract:      workload.ExtractEvent,
		now:          time.Now,
	}
	if s.budget <= 0 {
		s.budget = DefaultBudget
	}
	if s.maxStrikes <= 0 {
		s.maxStrikes = DefaultMaxStrikes
	}
	if s.maxScanBytes == 0 {
		s.maxScanBytes = DefaultMaxScanBytes
	}
	metrics.WorkloadFeaturesTripped.Set(0)
	return s
}

// Active reports whether this stamper will build features.
func (s *Stamper) Active() bool { return s != nil && !s.tripped.Load() }

// Capture is the request side, taken inline. It holds the message slice by
// value (the Message structs are copied, their text is not), so a later
// rewrite of req.Messages (reduction, an experiment override) cannot change
// what Build reads, and holding it costs one slice header per message.
type Capture struct {
	messages      []types.Message
	offeredTools  []string
	schema        bool
	streaming     bool
	multimodal    bool
	attachments   int
	toolResults   int
	assistantMsgs int
}

// Capture records the request's structure. Cheap and inline: no text is
// read or copied. Returns nil when the stamper is off or req is nil, and the
// event then carries no workload_features.
func (s *Stamper) Capture(req *types.ChatRequest) *Capture {
	if !s.Active() || req == nil {
		return nil
	}
	c := &Capture{
		messages:  append([]types.Message(nil), req.Messages...),
		schema:    req.ResponseFormat != nil && req.ResponseFormat.Type != "" && req.ResponseFormat.Type != "text",
		streaming: req.Stream,
	}
	for _, t := range req.Tools {
		if t.Function.Name != "" {
			c.offeredTools = append(c.offeredTools, t.Function.Name)
		}
	}
	for _, f := range req.Functions {
		if f.Name != "" {
			c.offeredTools = append(c.offeredTools, f.Name)
		}
	}
	for _, m := range req.Messages {
		if m.Role == "tool" || m.ToolCallID != "" {
			c.toolResults++
		}
		if parts, ok := m.Content.([]types.ContentPart); ok {
			for _, p := range parts {
				if p.Type == "image_url" || p.ImageURL != nil {
					c.multimodal = true
					c.attachments++
				}
			}
		}
	}
	return c
}

// Response is the settled side, read from the routing sidecar at emit time.
type Response struct {
	InputTokens         int // uncached prompt tokens, as the vendor reports them
	OutputTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
	FinishReason        string
	CalledTools         []string
	Retried             bool
}

// Build computes data.workload_features. Fail-open: nil on a nil capture, a
// tripped stamper, a panic or (for this call) nothing else; an overrun still
// returns the value it computed, and counts a strike.
func (s *Stamper) Build(c *Capture, r Response) (out *workload.EventFeatures) {
	if c == nil || !s.Active() {
		return nil
	}
	start := s.now()
	defer func() {
		if p := recover(); p != nil {
			out = nil
			metrics.WorkloadFeaturesTotal.WithLabelValues(OutcomePanic).Inc()
			if s.log != nil {
				s.log.WithFields(logrus.Fields{
					"event": "aiqg.workload_features_panic",
					"panic": p,
					"stack": string(debug.Stack()),
				}).Error("workload features extractor panicked; the event carries no workload_features")
			}
			s.strike()
		}
	}()

	o := workload.Observation{
		Vantage:             workload.VantageSettled,
		OfferedTools:        c.offeredTools,
		JSONSchemaOut:       c.schema,
		Streaming:           c.streaming,
		Multimodal:          c.multimodal,
		Attachments:         c.attachments,
		InputTokens:         r.InputTokens + r.CacheReadTokens + r.CacheCreationTokens,
		OutputTokens:        r.OutputTokens,
		CacheReadTokens:     r.CacheReadTokens,
		CacheCreationTokens: r.CacheCreationTokens,
		FinishReason:        normalizeFinish(r.FinishReason),
		Retried:             r.Retried,
	}
	// Text is truncated per message to one byte past the scan cap before it
	// is joined, so a part-list message costs at most MaxScanBytes to
	// assemble, and the extractor still sees that the cap was reached (and
	// sets scan_capped).
	perMsg := s.maxScanBytes + 1
	if s.maxScanBytes < 0 {
		perMsg = 1
	}
	msgs := make([]workload.Message, 0, len(c.messages))
	for _, m := range c.messages {
		text := messageText(m.Content, perMsg)
		if m.Role == "system" || m.Role == "developer" {
			o.SystemPrompt += text
		}
		msgs = append(msgs, workload.Message{Role: m.Role, Text: text})
	}
	// System text is scanned once, as SystemPrompt, not again as a message.
	for i := range msgs {
		if msgs[i].Role == "system" || msgs[i].Role == "developer" {
			msgs[i].Text = ""
		}
	}
	o.Messages = msgs
	o.Depth = workload.DepthOf(msgs)
	for _, n := range r.CalledTools {
		o.CalledTools = append(o.CalledTools, workload.ToolCall{Name: n})
	}

	ev := s.extract(o, workload.EventOptions{MaxScanBytes: s.maxScanBytes, ToolResults: c.toolResults})

	took := s.now().Sub(start)
	metrics.WorkloadFeaturesDurationSeconds.Observe(took.Seconds())
	if took > s.budget {
		metrics.WorkloadFeaturesTotal.WithLabelValues(OutcomeOverBudget).Inc()
		if s.log != nil {
			s.log.WithFields(logrus.Fields{
				"event":  "aiqg.workload_features_over_budget",
				"took":   took.String(),
				"budget": s.budget.String(),
			}).Warn("workload features extractor exceeded its budget")
		}
		s.strike()
	} else {
		s.strikes.Store(0)
		metrics.WorkloadFeaturesTotal.WithLabelValues(OutcomeStamped).Inc()
	}
	return &ev
}

func (s *Stamper) strike() {
	if s.strikes.Add(1) >= s.maxStrikes && s.tripped.CompareAndSwap(false, true) {
		metrics.WorkloadFeaturesTripped.Set(1)
		if s.log != nil {
			s.log.WithFields(logrus.Fields{
				"event":       "aiqg.workload_features_tripped",
				"max_strikes": s.maxStrikes,
				"budget":      s.budget.String(),
			}).Error("workload features stamping switched off for this pod after repeated panics or overruns")
		}
	}
}

// normalizeFinish maps vendor spellings of a length stop onto "length", the
// value the shared extractor reads as truncated.
func normalizeFinish(fr string) string {
	if fr == "max_tokens" {
		return "length"
	}
	return fr
}

// messageText returns a message's text, at most max bytes. A plain string is
// sliced, not copied; a part list is joined up to the cap.
func messageText(content interface{}, max int) string {
	switch c := content.(type) {
	case string:
		if len(c) > max {
			return c[:max]
		}
		return c
	case []types.ContentPart:
		var n int
		for _, p := range c {
			if p.Type == "text" || (p.Type == "" && p.Text != "") {
				n += len(p.Text)
			}
		}
		if n > max {
			n = max
		}
		buf := make([]byte, 0, n)
		for _, p := range c {
			if p.Type != "text" && !(p.Type == "" && p.Text != "") {
				continue
			}
			room := n - len(buf)
			if room <= 0 {
				break
			}
			t := p.Text
			if len(t) > room {
				t = t[:room]
			}
			buf = append(buf, t...)
		}
		return string(buf)
	}
	return ""
}
