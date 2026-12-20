package content

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/IBM/sarama"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
)

// fakeProducer is the part of sarama.AsyncProducer the publisher uses. The
// embedded nil interface panics on anything else, which is the point: the
// publisher must not grow a dependency on, say, transactions unnoticed.
type fakeProducer struct {
	sarama.AsyncProducer
	in     chan *sarama.ProducerMessage
	errs   chan *sarama.ProducerError
	closed bool
}

func newFake(buf int) *fakeProducer {
	return &fakeProducer{in: make(chan *sarama.ProducerMessage, buf), errs: make(chan *sarama.ProducerError, 4)}
}

func (f *fakeProducer) Input() chan<- *sarama.ProducerMessage { return f.in }
func (f *fakeProducer) Errors() <-chan *sarama.ProducerError  { return f.errs }
func (f *fakeProducer) AsyncClose() {
	if !f.closed {
		f.closed = true
		close(f.errs)
	}
}

func TestSelectorPrefix(t *testing.T) {
	s := Selector{UseCasePrefixes: []string{"loc."}}
	cases := map[string]bool{
		"loc.training.course-text": true,
		"loc.":                     true,
		"sdlc.review":              false,
		"":                         false,
		"xloc.training":            false,
	}
	for uc, want := range cases {
		if got := s.Selects(map[string]string{"use_case": uc}); got != want {
			t.Errorf("use_case %q: got %v want %v", uc, got, want)
		}
	}
	if (Selector{}).Selects(map[string]string{"use_case": "loc.x"}) {
		t.Error("an empty selector must select nothing")
	}
	if s.Selects(nil) {
		t.Error("nil labels must not be selected")
	}
}

func TestCapKeepsUTF8AndRecordsField(t *testing.T) {
	m := Message{LastUser: strings.Repeat("é", 10), Output: "short"}
	m.Cap(5) // "é" is 2 bytes, so 5 bytes must cut back to 4
	if m.LastUser != "éé" || !utf8.ValidString(m.LastUser) {
		t.Fatalf("cut mid-rune: %q", m.LastUser)
	}
	if m.Output != "short" {
		t.Fatalf("untouched field changed: %q", m.Output)
	}
	if len(m.Truncated) != 1 || m.Truncated[0] != "last_user" {
		t.Fatalf("truncated = %v", m.Truncated)
	}
}

func TestPublishQueuesKeyedMessage(t *testing.T) {
	f := newFake(1)
	kp := newKafkaPublisher(f, "tas.aiqg.content.v1")
	defer kp.Close()

	if !kp.Publish(Message{ResponseEventID: "evt-1", TenantID: "t1", LastUser: "hi", Output: "salut", OccurredAt: time.Unix(0, 0)}) {
		t.Fatal("publish refused with room in the buffer")
	}
	msg := <-f.in
	if k, _ := msg.Key.Encode(); string(k) != "evt-1" {
		t.Fatalf("key = %q, want the response event id", k)
	}
	body, _ := msg.Value.Encode()
	var got Message
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Schema != SchemaVersion || got.Output != "salut" || got.TenantID != "t1" {
		t.Fatalf("body = %+v", got)
	}
}

// The property the whole design rests on: a full buffer drops, it never
// waits. If Publish blocked here the test would hang until the deadline.
func TestPublishNeverBlocksWhenFull(t *testing.T) {
	f := newFake(1)
	kp := newKafkaPublisher(f, "topic")
	defer kp.Close()

	before := testutil.ToFloat64(metrics.ContentPublishTotal.WithLabelValues(metrics.ContentDroppedFull))
	if !kp.Publish(Message{ResponseEventID: "a"}) {
		t.Fatal("first publish should fill the buffer")
	}
	done := make(chan bool)
	go func() { done <- kp.Publish(Message{ResponseEventID: "b"}) }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("second publish accepted into a full buffer")
		}
	case <-time.After(time.Second):
		t.Fatal("Publish blocked on a full buffer")
	}
	if after := testutil.ToFloat64(metrics.ContentPublishTotal.WithLabelValues(metrics.ContentDroppedFull)); after != before+1 {
		t.Fatalf("dropped_full went %v -> %v, want +1", before, after)
	}
}

func TestSendErrorsAreCounted(t *testing.T) {
	f := newFake(1)
	kp := newKafkaPublisher(f, "topic")
	var seen error
	kp.OnError = func(err error) { seen = err }
	before := testutil.ToFloat64(metrics.ContentPublishTotal.WithLabelValues(metrics.ContentSendError))
	f.errs <- &sarama.ProducerError{Err: sarama.ErrOutOfBrokers}
	_ = kp.Close() // drains the error channel before returning
	if seen == nil {
		t.Fatal("OnError not called")
	}
	if after := testutil.ToFloat64(metrics.ContentPublishTotal.WithLabelValues(metrics.ContentSendError)); after != before+1 {
		t.Fatalf("send_error went %v -> %v", before, after)
	}
}

func TestPublishAfterCloseIsRefused(t *testing.T) {
	f := newFake(1)
	kp := newKafkaPublisher(f, "topic")
	_ = kp.Close()
	_ = kp.Close() // idempotent
	if kp.Publish(Message{ResponseEventID: "x"}) {
		t.Fatal("publish accepted after close")
	}
}

// flow_id is additive: present when set, absent (omitempty) when not.
func TestFlowIDWireShape(t *testing.T) {
	b, _ := json.Marshal(Message{ResponseEventID: "e", FlowID: "flow-1"})
	if !strings.Contains(string(b), `"flow_id":"flow-1"`) {
		t.Fatalf("flow_id missing: %s", b)
	}
	b, _ = json.Marshal(Message{ResponseEventID: "e"})
	if strings.Contains(string(b), "flow_id") {
		t.Fatalf("empty flow_id must be omitted: %s", b)
	}
}
