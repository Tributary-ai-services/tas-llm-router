package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/content"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

// AIQGContentConfig configures the content topic (Plan #24 1b). Off unless
// Topic and at least one use-case prefix are set: an enabled topic with no
// selection would publish nothing, and an empty topic name is a config error
// that should not silently pick a default.
type AIQGContentConfig struct {
	Topic           string   `yaml:"topic"`
	UseCasePrefixes []string `yaml:"use_case_prefixes"`
	BufferSize      int      `yaml:"buffer_size"`
	MaxFieldBytes   int      `yaml:"max_field_bytes"`
}

func (c AIQGContentConfig) active() bool {
	if c.Topic == "" {
		return false
	}
	for _, p := range c.UseCasePrefixes {
		if p != "" {
			return true
		}
	}
	return false
}

// contentPublisher decides, per completed response, whether its text goes to
// the content topic, and hands it off without waiting. Nil-safe: a nil
// publisher is a no-op, so call sites need no guard.
type contentPublisher struct {
	pub      content.Publisher
	selector content.Selector
	maxField int
}

// newContentPublisher builds the publisher, or returns nil when the topic is
// off or Kafka cannot be reached at startup. Like the event emitter (#176), a
// telemetry backend being down must never stop the gateway serving.
func newContentPublisher(cfg AIQGContentConfig, brokers []string, log *logrus.Logger) *contentPublisher {
	if !cfg.active() {
		return nil
	}
	kp, err := content.NewKafkaPublisher(brokers, cfg.Topic, cfg.BufferSize)
	if err != nil {
		log.WithError(err).WithField("topic", cfg.Topic).
			Error("AIQG content publisher disabled: Kafka unavailable at startup")
		return nil
	}
	// At most one log line per minute for async send failures; the counter
	// carries the rate.
	var last time.Time
	kp.OnError = func(err error) {
		if now := time.Now(); now.Sub(last) > time.Minute {
			last = now
			log.WithError(err).WithField("topic", cfg.Topic).Warn("AIQG content publish failed")
		}
	}
	log.WithFields(logrus.Fields{
		"topic":    cfg.Topic,
		"brokers":  brokers,
		"use_case": cfg.UseCasePrefixes,
	}).Info("AIQG content publisher wired")
	return &contentPublisher{
		pub:      kp,
		selector: content.Selector{UseCasePrefixes: cfg.UseCasePrefixes},
		maxField: cfg.MaxFieldBytes,
	}
}

func (cp *contentPublisher) close() {
	if cp != nil && cp.pub != nil {
		_ = cp.pub.Close()
	}
}

// maybePublish is the non-streaming entry point.
func (cp *contentPublisher) maybePublish(ctx context.Context, w http.ResponseWriter, req *types.ChatRequest, resp *types.ChatResponse) {
	if cp == nil || resp == nil {
		return
	}
	cp.publishCompleted(ctx, w, req, extractResponseContent(resp), false)
}

// maybePublishStream is the streaming entry point. A stream that died
// mid-flight is not published: its text is a fragment the caller never fully
// received, so any check on it would score a vendor failure as quality.
func (cp *contentPublisher) maybePublishStream(ctx context.Context, w http.ResponseWriter, req *types.ChatRequest, buf *streamBuffer) {
	if cp == nil || buf == nil {
		return
	}
	if buf.incomplete {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentStreamError).Inc()
		return
	}
	cp.publishCompleted(ctx, w, req, buf.text(), true)
}

func (cp *contentPublisher) publishCompleted(ctx context.Context, w http.ResponseWriter, req *types.ChatRequest, output string, streamed bool) {
	if req == nil {
		return
	}
	// Selection first: the common case is a request no model wants, and it
	// should cost one map lookup.
	labels := middleware.RequestLabelsFromContext(ctx)
	if !cp.selector.Selects(labels) {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentNotSelected).Inc()
		return
	}
	eventID := w.Header().Get("TAS-Response-Event-Id")
	if eventID == "" {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentNoEventID).Inc()
		return
	}
	tok := tokens.FromContext(ctx)
	if tok == nil || tok.TenantID == "" {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentNotAttributed).Inc()
		return
	}
	if strings.TrimSpace(output) == "" {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentEmpty).Inc()
		return
	}
	m := content.Message{
		ResponseEventID: eventID,
		TenantID:        tok.TenantID,
		AIQGAccountID:   tok.AIQGAccountID,
		SourceApp:       tok.SourceApp,
		Labels:          labels,
		System:          systemText(req.Messages),
		LastUser:        lastUserText(req.Messages),
		Output:          output,
		Streamed:        streamed,
		OccurredAt:      time.Now().UTC(),
	}
	// Vendor and model from the routing snapshot, the same source the
	// response event's model field is written from, so the worker's rows join
	// to event_metrics on the same values (see judgeCompleted).
	if r := middleware.RoutingFromContext(ctx); r != nil {
		snap := r.Snapshot()
		m.Vendor, m.Model, m.FinishReason = snap.Vendor, snap.Model, snap.FinishReason
	}
	m.Cap(cp.maxField)
	// The effective flow id is only known once the response event is built,
	// which happens in the AIQG middleware's deferred path after this handler
	// returns (the linked tier needs a linkage-store lookup). So under the
	// middleware the publish waits for that; without it (no event, so no flow
	// to agree with) it goes now.
	if middleware.OnEventEmitted(ctx, func(ev middleware.EmittedEvent) {
		m.FlowID = ev.FlowID
		cp.pub.Publish(m)
	}) {
		return
	}
	cp.pub.Publish(m)
}

// systemText joins every system message's text.
func systemText(messages []types.Message) string {
	var parts []string
	for _, m := range messages {
		if m.Role == "system" {
			if s := messageContentString(m.Content); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "\n")
}
