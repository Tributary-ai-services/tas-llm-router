package middleware

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

func labelsHeader(vals ...string) http.Header {
	h := http.Header{}
	for _, v := range vals {
		h.Add(LabelsHeader, v)
	}
	return h
}

func TestParseLabels_Valid(t *testing.T) {
	cases := []struct {
		name string
		h    http.Header
		want map[string]string
	}{
		{"absent", http.Header{}, nil},
		{"blank", labelsHeader("  ; , "), nil},
		{"semicolons", labelsHeader("target_locale=fr-CA; content_type=course_text; risk=graded"),
			map[string]string{"target_locale": "fr-CA", "content_type": "course_text", "risk": "graded"}},
		{"commas (proxy-folded)", labelsHeader("a=1, b=2"), map[string]string{"a": "1", "b": "2"}},
		{"repeated header", labelsHeader("target_locale=fr-CA", "channel=app"),
			map[string]string{"target_locale": "fr-CA", "channel": "app"}},
		{"percent-decoded", labelsHeader("note=a%3Bb%2Cc%3Dd", "city=Montr%C3%A9al", "sp=two words"),
			map[string]string{"note": "a;b,c=d", "city": "Montréal", "sp": "two words"}},
		{"value may contain = after first", labelsHeader("expr=a=b"), map[string]string{"expr": "a=b"}},
		{"max key len", labelsHeader("a" + strings.Repeat("b", 39) + "=x"),
			map[string]string{"a" + strings.Repeat("b", 39): "x"}},
		{"max value len (runes)", labelsHeader("k=" + strings.Repeat("é", 128)),
			map[string]string{"k": strings.Repeat("é", 128)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseLabels(tc.h)
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestParseLabels_SixteenAllowed(t *testing.T) {
	var parts []string
	for i := 0; i < 16; i++ {
		parts = append(parts, fmt.Sprintf("k%d=v", i))
	}
	got, err := parseLabels(labelsHeader(strings.Join(parts, ";")))
	if err != nil || len(got) != 16 {
		t.Fatalf("len=%d err=%v", len(got), err)
	}
}

func TestParseLabels_Invalid(t *testing.T) {
	var seventeen []string
	for i := 0; i < 17; i++ {
		seventeen = append(seventeen, fmt.Sprintf("k%d=v", i))
	}
	cases := []struct {
		name    string
		h       http.Header
		wantMsg string
	}{
		{"no equals", labelsHeader("target_locale"), "not key=value"},
		{"uppercase key", labelsHeader("Target=x"), "key must match"},
		{"leading digit", labelsHeader("1k=x"), "key must match"},
		{"hyphen key", labelsHeader("target-locale=x"), "key must match"},
		{"key too long", labelsHeader("a" + strings.Repeat("b", 40) + "=x"), "key must match"},
		{"empty key", labelsHeader("=x"), "key must match"},
		{"empty value", labelsHeader("k="), "is empty"},
		{"value too long", labelsHeader("k=" + strings.Repeat("x", 129)), "exceeds 128"},
		{"control char", labelsHeader("k=a%00b"), "non-printable"},
		{"tab", labelsHeader("k=a%09b"), "non-printable"},
		{"bad escape", labelsHeader("k=%zz"), "percent-escape"},
		{"invalid utf8", labelsHeader("k=%ff"), "UTF-8"},
		{"duplicate", labelsHeader("k=a; k=b"), "repeated"},
		{"duplicate across headers", labelsHeader("k=a", "k=b"), "repeated"},
		{"seventeen", labelsHeader(strings.Join(seventeen, ";")), "more than 16"},
		{"header too big", labelsHeader("k="+strings.Repeat("x", 100), strings.Repeat("y", 2000)), "exceeds 2048 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseLabels(tc.h)
			if !errors.Is(err, ErrLabelsInvalid) {
				t.Fatalf("err=%v got=%v; want ErrLabelsInvalid", err, got)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("err=%q want substring %q", err, tc.wantMsg)
			}
		})
	}
}

// The 400 body must never reflect caller-controlled bytes beyond a key that
// already passed the key pattern.
func TestParseLabels_ErrorDoesNotEchoValuesOrBadKeys(t *testing.T) {
	_, err := parseLabels(labelsHeader("<script>=x"))
	if err == nil || strings.Contains(err.Error(), "<script>") {
		t.Fatalf("bad key echoed: %v", err)
	}
	_, err = parseLabels(labelsHeader("k=" + strings.Repeat("S", 129)))
	if err == nil || strings.Contains(err.Error(), "SSSS") {
		t.Fatalf("value echoed: %v", err)
	}
}

func TestParseHeaders_CarriesLabels(t *testing.T) {
	req := newReq(t, map[string]string{"TAS-Labels": "risk=graded"})
	h, err := ParseHeaders(req)
	if err != nil {
		t.Fatal(err)
	}
	if h.Labels["risk"] != "graded" {
		t.Fatalf("labels=%v", h.Labels)
	}
}

func TestStripFromOutbound_RemovesLabels(t *testing.T) {
	req := newReq(t, map[string]string{"TAS-Labels": "risk=graded"})
	StripFromOutbound(req)
	if req.Header.Get("TAS-Labels") != "" {
		t.Fatal("TAS-Labels must not reach the vendor")
	}
}

func TestAIQG_InvalidLabelsReturns400(t *testing.T) {
	next := &echoHandler{}
	em := &events.MemoryEmitter{}
	mw := NewAIQG(AIQGConfig{Strict: true, Logger: silentLogger(), Emitter: em})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc")
	req.Header.Set("Authorization", "Bearer sk")
	req.Header.Set("TAS-Labels", "Bad-Key=x")
	rec := httptest.NewRecorder()
	mw(next).ServeHTTP(rec, req)

	if next.called {
		t.Fatal("downstream called despite invalid labels")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d want 400", rec.Code)
	}
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "aiqg_header_invalid" || !strings.Contains(body.Error.Message, "TAS-Labels") {
		t.Fatalf("body=%s", rec.Body.String())
	}
}

func TestAIQG_LabelsLandOnBothEvents(t *testing.T) {
	em := &events.MemoryEmitter{}
	resolver := tokens.NewMapResolver([]tokens.ConfigToken{
		{Token: "tas_qg_live_abc", TenantID: "t1", AIQGAccountID: "a1"},
	})
	mw := NewAIQG(AIQGConfig{Strict: true, Logger: silentLogger(), Emitter: em, Resolver: resolver})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc")
	req.Header.Set("Authorization", "Bearer sk")
	req.Header.Add("TAS-Labels", "target_locale=fr-CA; content_type=course_text; risk=graded")
	req.Header.Add("TAS-Labels", "channel=app")
	// A label named like a built-in field must not override it.
	req.Header.Add("TAS-Labels", "source_app=spoofed")
	req.Header.Set("TAS-Source-App", "real-app")
	rec := httptest.NewRecorder()
	mw(&echoHandler{}).ServeHTTP(rec, req)

	want := map[string]string{
		"target_locale": "fr-CA", "content_type": "course_text", "risk": "graded",
		"channel": "app", "source_app": "spoofed",
	}
	if len(em.Requests()) != 1 || len(em.Responses()) != 1 {
		t.Fatalf("emitted req=%d resp=%d", len(em.Requests()), len(em.Responses()))
	}
	rq, rs := em.Requests()[0].Data, em.Responses()[0].Data
	if !reflect.DeepEqual(rq.Labels, want) {
		t.Errorf("request labels=%v", rq.Labels)
	}
	if !reflect.DeepEqual(rs.Labels, want) {
		t.Errorf("response labels=%v", rs.Labels)
	}
	if rs.SourceApp != "real-app" || rq.SourceApp != "real-app" {
		t.Errorf("label overrode built-in source_app: req=%q resp=%q", rq.SourceApp, rs.SourceApp)
	}

	// Wire shape: data.labels is a flat string→string object — the contract
	// the aggregator stores verbatim at raw->'data'->'labels'.
	b, err := json.Marshal(em.Responses()[0])
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Data struct {
			Labels    map[string]string `json:"labels"`
			SourceApp string            `json:"source_app"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	if env.Data.Labels["target_locale"] != "fr-CA" || env.Data.SourceApp != "real-app" {
		t.Errorf("wire data=%+v", env.Data)
	}
}

func TestAIQG_NoLabelsOmitsField(t *testing.T) {
	em := &events.MemoryEmitter{}
	resolver := tokens.NewMapResolver([]tokens.ConfigToken{
		{Token: "tas_qg_live_abc", TenantID: "t1", AIQGAccountID: "a1"},
	})
	mw := NewAIQG(AIQGConfig{Strict: true, Logger: silentLogger(), Emitter: em, Resolver: resolver})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc")
	rec := httptest.NewRecorder()
	mw(&echoHandler{}).ServeHTTP(rec, req)

	b, _ := json.Marshal(em.Responses()[0])
	if strings.Contains(string(b), `"labels"`) {
		t.Errorf("labels key present without header: %s", b)
	}
}

// The content publisher (Plan #24 1b) selects on the request's labels after
// the response, from the context: the header itself is stripped before the
// vendor call, so the context is the only place they survive.
func TestAIQG_LabelsReachHandlerContext(t *testing.T) {
	var got map[string]string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = RequestLabelsFromContext(r.Context())
	})
	mw := NewAIQG(AIQGConfig{Logger: silentLogger(), Emitter: &events.MemoryEmitter{}})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc")
	req.Header.Set("Authorization", "Bearer sk")
	req.Header.Set("TAS-Labels", "use_case=loc.training.course-text; target_locale=fr-CA")
	mw(next).ServeHTTP(httptest.NewRecorder(), req)

	if got["use_case"] != "loc.training.course-text" || got["target_locale"] != "fr-CA" {
		t.Fatalf("labels on ctx = %v", got)
	}
}
