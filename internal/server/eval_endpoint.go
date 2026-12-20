package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/credentials"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
)

// POST /internal/aiqg/eval/complete (Plan #24 1e).
//
// aiqg-dashboard-be's label worker judges published exchanges with an LLM. It
// must not call vendors itself: a vendor call made outside the gateway would
// bypass the tenant's BYOK key, the spend metering and the synthetic eval
// event, which are exactly what the judge path already gets right. So the
// worker asks the gateway, and the gateway makes the call through the same
// completeEval body the sampled judge uses.
//
// Internal only. Mounted only when AIQG_DASHBOARD_INTERNAL_AUTH_TOKEN is set,
// and every request must present it in Internal-Auth.
const evalCompletePath = "/internal/aiqg/eval/complete"

const (
	// evalPurposeLabelJudge is the only purpose accepted for now. The field
	// exists so a second caller is a deliberate addition, not a silent reuse
	// that files its spend under the wrong path.
	evalPurposeLabelJudge = "label_judge"

	evalCompleteMaxBody   = 1 << 20 // 1 MiB
	evalDefaultMaxTokens  = 1024    // the judge's budget; see routerCompletion.Complete
	evalMaxMaxTokens      = 4096
	evalCompleteTimeout   = 120 * time.Second
	evalInternalAuthHdr   = "Internal-Auth"
	evalErrInternalAuth   = "internal_auth"
	evalErrInvalidRequest = "invalid_request"
	evalErrVendorExcluded = "vendor_excluded"
	evalErrBYOKSkipped    = "byok_skipped"
	evalErrJudgeFailed    = "judge_call_failed"
)

// evalCompleteRequest is the request body. Unknown fields are ignored so the
// caller can add fields ahead of the gateway.
type evalCompleteRequest struct {
	TenantID       string   `json:"tenant_id"`
	AIQGAccountID  string   `json:"aiqg_account_id"`
	SourceApp      string   `json:"source_app"`
	ParentEventID  string   `json:"parent_event_id"`
	Purpose        string   `json:"purpose"`
	LabelModel     string   `json:"label_model"`
	Model          string   `json:"model"`
	System         string   `json:"system"`
	User           string   `json:"user"`
	MaxTokens      int      `json:"max_tokens"`
	ExcludeVendors []string `json:"exclude_vendors"`
}

type evalUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type evalCompleteResponse struct {
	Text   string    `json:"text"`
	Vendor string    `json:"vendor"`
	Model  string    `json:"model"`
	Usage  evalUsage `json:"usage"`
}

// newEvalRunner builds the holder of router + emitter + BYOK resolver the
// endpoint needs. It is a judgeRunner with no sampling configured, so the
// endpoint does not depend on the sampled judge being enabled: the two share
// key resolution and event emission, not their on/off switch.
func newEvalRunner(router *routing.Router, emitter events.Emitter, region string, creds *credentials.Resolver, log *logrus.Logger) *judgeRunner {
	if router == nil {
		return nil
	}
	return &judgeRunner{router: router, emitter: emitter, region: region, creds: creds, log: log}
}

// writeEvalError writes {"error":{"code":..., "message":..., ...extra}}.
func writeEvalError(w http.ResponseWriter, status int, code, message string, extra map[string]string) {
	body := map[string]string{"code": code}
	if message != "" {
		body["message"] = message
	}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
}

// validate checks the request and applies the max_tokens default. It returns
// a message for the caller; none of it echoes prompt text.
func (r *evalCompleteRequest) validate() error {
	for _, f := range []struct{ name, v string }{
		{"tenant_id", r.TenantID},
		{"parent_event_id", r.ParentEventID},
		{"purpose", r.Purpose},
		{"model", r.Model},
		{"user", r.User},
	} {
		if strings.TrimSpace(f.v) == "" {
			return fmt.Errorf("%s is required", f.name)
		}
	}
	if r.Purpose != evalPurposeLabelJudge {
		return fmt.Errorf("purpose %q is not accepted (only %q)", r.Purpose, evalPurposeLabelJudge)
	}
	switch {
	case r.MaxTokens < 0:
		return errors.New("max_tokens must not be negative")
	case r.MaxTokens == 0:
		r.MaxTokens = evalDefaultMaxTokens
	case r.MaxTokens > evalMaxMaxTokens:
		return fmt.Errorf("max_tokens must be at most %d", evalMaxMaxTokens)
	}
	return nil
}

// handleEvalComplete serves POST /internal/aiqg/eval/complete. Never logs the
// system, user or response text.
func (s *Server) handleEvalComplete(w http.ResponseWriter, r *http.Request) {
	got := r.Header.Get(evalInternalAuthHdr)
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.evalAuthToken)) != 1 {
		writeEvalError(w, http.StatusUnauthorized, evalErrInternalAuth, "missing or invalid Internal-Auth", nil)
		return
	}

	var req evalCompleteRequest
	r.Body = http.MaxBytesReader(w, r.Body, evalCompleteMaxBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		msg := "invalid JSON body"
		if errors.As(err, &tooBig) {
			msg = "body exceeds 1 MiB"
		}
		writeEvalError(w, http.StatusBadRequest, evalErrInvalidRequest, msg, nil)
		return
	}
	if err := req.validate(); err != nil {
		writeEvalError(w, http.StatusBadRequest, evalErrInvalidRequest, err.Error(), nil)
		return
	}

	labels := map[string]string{"eval_purpose": req.Purpose}
	if req.LabelModel != "" {
		labels["label_model"] = req.LabelModel
	}
	attr := &evalAttribution{
		TenantID:      req.TenantID,
		AIQGAccountID: req.AIQGAccountID,
		SourceApp:     req.SourceApp,
		ParentEventID: req.ParentEventID,
		Labels:        labels,
		Path:          metrics.SpendPathLabelJudge,
	}

	maxTokens := req.MaxTokens
	chat := &types.ChatRequest{Model: req.Model, MaxTokens: &maxTokens}
	if req.System != "" {
		chat.Messages = append(chat.Messages, types.Message{Role: "system", Content: req.System})
	}
	chat.Messages = append(chat.Messages, types.Message{Role: "user", Content: req.User})

	ctx, cancel := context.WithTimeout(r.Context(), evalCompleteTimeout)
	defer cancel()
	ctx = withEvalAttribution(ctx, attr)

	log := s.logger.WithFields(logrus.Fields{
		"tenant_id":       req.TenantID,
		"parent_event_id": req.ParentEventID,
		"purpose":         req.Purpose,
		"label_model":     req.LabelModel,
		"model":           req.Model,
	})

	res, err := completeEval(ctx, s.evalRunner.router, s.evalRunner, chat, req.ExcludeVendors)
	var excluded *errEvalVendorExcluded
	switch {
	case errors.As(err, &excluded):
		writeEvalError(w, http.StatusConflict, evalErrVendorExcluded,
			"the vendor routing selected for this model is excluded", map[string]string{"vendor": excluded.Vendor})
		return
	case errors.Is(err, errEvalSkippedBYOK):
		writeEvalError(w, http.StatusConflict, evalErrBYOKSkipped,
			"tenant is BYOK-only with no stored key for the routed vendor", nil)
		return
	case err != nil:
		log.WithError(err).Warn("aiqg eval: label judge call failed")
		writeEvalError(w, http.StatusBadGateway, evalErrJudgeFailed, err.Error(), nil)
		return
	}

	usage := res.Resp.Usage
	if usage != nil {
		countSpend(metrics.SpendPathLabelJudge, res.Vendor, res.Model, usage)
	}
	s.evalRunner.emitEvalEvent(ctx, attr, res.Vendor, res.Model, usage, finishReasonOf(res.Resp))

	out := evalCompleteResponse{
		Text:   extractResponseContent(res.Resp),
		Vendor: res.Vendor,
		Model:  res.Model,
	}
	if usage != nil {
		out.Usage = evalUsage{PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
}
