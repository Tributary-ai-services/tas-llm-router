package workloadfx

import (
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	workload "github.com/Tributary-ai-services/aether-shared/go-aiqg-workload"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

func quiet() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func agentRequest() *types.ChatRequest {
	return &types.ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []types.Message{
			{Role: "system", Content: "You are a coding agent. SECRET-SYSTEM"},
			{Role: "user", Content: "Fix the failing test SECRET-USER"},
			{Role: "assistant", ToolCalls: []types.ToolCall{{ID: "t1", Function: types.Function{Name: "Read"}}}},
			{Role: "tool", ToolCallID: "t1", Content: "package main"},
			{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "and this"}, {Type: "image_url", ImageURL: &types.ImageURL{URL: "data:x"}}}},
		},
		Tools: []types.Tool{
			{Type: "function", Function: types.Function{Name: "Read"}},
			{Type: "function", Function: types.Function{Name: "Edit"}},
			{Type: "function", Function: types.Function{Name: "Bash"}},
		},
		Stream: true,
	}
}

func TestDefaultIsOn(t *testing.T) {
	if New(Config{}, quiet()) == nil {
		t.Fatal("zero Config must be on")
	}
	if s := New(Config{Disabled: true}, quiet()); s != nil || s.Active() || s.Capture(agentRequest()) != nil || s.Build(&Capture{}, Response{}) != nil {
		t.Fatal("disabled stamper must be nil and inert")
	}
}

func TestBuildStampsStructureAndNoText(t *testing.T) {
	s := New(Config{}, quiet())
	c := s.Capture(agentRequest())
	ev := s.Build(c, Response{InputTokens: 900, CacheReadTokens: 8000, OutputTokens: 120,
		FinishReason: "tool_use", CalledTools: []string{"Edit", "Edit", "Read"}})
	if ev == nil {
		t.Fatal("nil features")
	}
	if ev.Vantage != workload.VantageSettled || ev.WireVersion != workload.EventFeaturesVersion {
		t.Fatalf("stamps: %+v", ev)
	}
	if ev.MessageCount != 5 || ev.Depth != 1 || ev.OfferedToolCount != 3 || ev.CalledToolCount != 3 || ev.ToolResults != 1 {
		t.Fatalf("counts: msgs=%d depth=%d offered=%d called=%d results=%d", ev.MessageCount, ev.Depth, ev.OfferedToolCount, ev.CalledToolCount, ev.ToolResults)
	}
	if !ev.Streaming || !ev.Multimodal || ev.Attachments != 1 || ev.SystemBytesBucket != 1 {
		t.Fatalf("flags: %+v", ev)
	}
	if ev.InputTokens != 8900 || ev.CacheReadTokens != 8000 {
		t.Fatalf("input must include cache reads: %d", ev.InputTokens)
	}
	if !reflect.DeepEqual(ev.CalledTools, []string{"Edit", "Read"}) {
		t.Fatalf("called: %v", ev.CalledTools)
	}
	raw, _ := json.Marshal(ev)
	if strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "package main") {
		t.Fatalf("text on the event: %s", raw)
	}
	a, err := workload.ClassifyEvent(workload.SeedSpace(), raw)
	if err != nil || a.ClassID != "code.modification" {
		t.Fatalf("classify: %+v %v", a, err)
	}
}

// The capture is a copy: rewriting the request afterwards (reduction, an
// experiment override) does not change what is measured.
func TestCaptureIsIsolatedFromLaterRewrites(t *testing.T) {
	s := New(Config{}, quiet())
	req := agentRequest()
	c := s.Capture(req)
	req.Messages = req.Messages[:1]
	req.Tools = nil
	ev := s.Build(c, Response{})
	if ev.MessageCount != 5 || ev.OfferedToolCount != 3 {
		t.Fatalf("capture followed the rewrite: %+v", ev)
	}
}

func TestSchemaAndLengthStop(t *testing.T) {
	s := New(Config{}, quiet())
	req := &types.ChatRequest{Messages: []types.Message{{Role: "user", Content: "extract"}},
		ResponseFormat: &types.ResponseFormat{Type: "json_schema"}}
	ev := s.Build(s.Capture(req), Response{InputTokens: 10, OutputTokens: 5, FinishReason: "max_tokens"})
	if !ev.JSONSchemaOut || !ev.Truncated {
		t.Fatalf("schema=%v truncated=%v", ev.JSONSchemaOut, ev.Truncated)
	}
	req.ResponseFormat = &types.ResponseFormat{Type: "text"}
	if ev := s.Build(s.Capture(req), Response{}); ev.JSONSchemaOut {
		t.Fatal("text response_format is not structured output")
	}
}

func TestScanIsCapped(t *testing.T) {
	s := New(Config{MaxScanBytes: 100}, quiet())
	long := strings.Repeat("Document 1: x. ", 100)
	ev := s.Build(s.Capture(&types.ChatRequest{Messages: []types.Message{{Role: "user", Content: long}}}), Response{})
	if !ev.ScanCapped || ev.RetrievalMarkers > 8 {
		t.Fatalf("capped=%v markers=%d", ev.ScanCapped, ev.RetrievalMarkers)
	}
	if got := messageText([]types.ContentPart{{Type: "text", Text: "abcdef"}, {Type: "text", Text: "ghij"}}, 8); got != "abcdefgh" {
		t.Fatalf("messageText = %q", got)
	}
}

func TestPanicIsFailOpenAndTrips(t *testing.T) {
	s := New(Config{MaxStrikes: 2}, quiet())
	s.extract = func(workload.Observation, workload.EventOptions) workload.EventFeatures { panic("boom") }
	c := s.Capture(agentRequest())
	if s.Build(c, Response{}) != nil {
		t.Fatal("panic must yield nil")
	}
	if !s.Active() {
		t.Fatal("one strike must not trip")
	}
	_ = s.Build(c, Response{})
	if s.Active() {
		t.Fatal("two consecutive strikes must trip")
	}
	if s.Capture(agentRequest()) != nil || s.Build(c, Response{}) != nil {
		t.Fatal("tripped stamper must be inert")
	}
}

func TestOverBudgetStampsButStrikes(t *testing.T) {
	s := New(Config{MaxStrikes: 3, Budget: time.Millisecond}, quiet())
	clock := time.Unix(0, 0)
	s.now = func() time.Time { clock = clock.Add(5 * time.Millisecond); return clock }
	c := s.Capture(agentRequest())
	for i := 0; i < 2; i++ {
		if s.Build(c, Response{}) == nil {
			t.Fatal("an overrun still returns its value")
		}
	}
	// A build inside the budget resets the count.
	s.now = time.Now
	_ = s.Build(c, Response{})
	if s.strikes.Load() != 0 || !s.Active() {
		t.Fatal("success must reset strikes")
	}
}

func BenchmarkBuild(b *testing.B) {
	s := New(Config{}, quiet())
	big := strings.Repeat("Some ordinary prose about the codebase. ", 1700) // ~66 KiB
	req := agentRequest()
	req.Messages = append(req.Messages, types.Message{Role: "user", Content: big})
	c := s.Capture(req)
	r := Response{InputTokens: 20000, OutputTokens: 300, CalledTools: []string{"Edit"}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = s.Build(c, r)
	}
}
