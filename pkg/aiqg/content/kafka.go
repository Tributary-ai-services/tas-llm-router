package content

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/IBM/sarama"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
)

// DefaultBufferSize is the producer's input buffer, in messages. At the 32 KiB
// field cap a full buffer holds at most ~25 MiB; in practice a few MiB.
const DefaultBufferSize = 256

// KafkaPublisher publishes through a sarama AsyncProducer. Publish never
// blocks: it offers the message to the producer's input channel and, if the
// channel is full, drops it and counts the drop.
//
// Delivery is at-most-once by design. Acks are leader-only and there is no
// idempotence: a lost content message costs one unlabeled response, while a
// gateway that waits for Kafka costs every request its latency.
type KafkaPublisher struct {
	producer sarama.AsyncProducer
	topic    string

	mu     sync.RWMutex
	closed bool
	done   chan struct{}

	// OnError, if set, is called for each asynchronous send failure (for a
	// rate-limited log line). Must not block.
	OnError func(error)
}

// NewKafkaPublisher connects an AsyncProducer to brokers. bufferSize <= 0
// uses DefaultBufferSize.
func NewKafkaPublisher(brokers []string, topic string, bufferSize int) (*KafkaPublisher, error) {
	if len(brokers) == 0 {
		return nil, errors.New("content.NewKafkaPublisher: at least one broker required")
	}
	if topic == "" {
		return nil, errors.New("content.NewKafkaPublisher: topic required")
	}
	if bufferSize <= 0 {
		bufferSize = DefaultBufferSize
	}
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V3_6_0_0
	cfg.ChannelBufferSize = bufferSize
	cfg.Producer.RequiredAcks = sarama.WaitForLocal
	cfg.Producer.Retry.Max = 2
	cfg.Producer.Retry.Backoff = 100 * time.Millisecond
	cfg.Producer.Return.Successes = false
	cfg.Producer.Return.Errors = true
	cfg.Producer.Compression = sarama.CompressionSnappy
	cfg.Producer.Flush.Frequency = 200 * time.Millisecond
	cfg.Producer.MaxMessageBytes = 1 << 20

	p, err := sarama.NewAsyncProducer(brokers, cfg)
	if err != nil {
		return nil, fmt.Errorf("content.NewKafkaPublisher: %w", err)
	}
	return newKafkaPublisher(p, topic), nil
}

func newKafkaPublisher(p sarama.AsyncProducer, topic string) *KafkaPublisher {
	kp := &KafkaPublisher{producer: p, topic: topic, done: make(chan struct{})}
	go kp.drainErrors()
	return kp
}

func (k *KafkaPublisher) drainErrors() {
	defer close(k.done)
	for perr := range k.producer.Errors() {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentSendError).Inc()
		if k.OnError != nil && perr != nil {
			k.OnError(perr.Err)
		}
	}
}

// Publish offers m to the producer without waiting. It returns false when the
// message was dropped (buffer full, publisher closed, or unmarshalable).
func (k *KafkaPublisher) Publish(m Message) bool {
	if k == nil {
		return false
	}
	m.Schema = SchemaVersion
	body, err := json.Marshal(m)
	if err != nil {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentSendError).Inc()
		return false
	}
	msg := &sarama.ProducerMessage{
		Topic: k.topic,
		Key:   sarama.StringEncoder(m.ResponseEventID),
		Value: sarama.ByteEncoder(body),
		Headers: []sarama.RecordHeader{
			{Key: []byte("schema"), Value: []byte(SchemaVersion)},
			{Key: []byte("content-type"), Value: []byte("application/json")},
		},
	}
	// The read lock only guards against sending on a closed input channel; it
	// is never held while waiting on Kafka.
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.closed {
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentDroppedFull).Inc()
		return false
	}
	select {
	case k.producer.Input() <- msg:
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentQueued).Inc()
		return true
	default:
		metrics.ContentPublishTotal.WithLabelValues(metrics.ContentDroppedFull).Inc()
		return false
	}
}

// Close flushes what is buffered and stops the producer. Safe to call more
// than once.
func (k *KafkaPublisher) Close() error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return nil
	}
	k.closed = true
	k.mu.Unlock()
	k.producer.AsyncClose()
	<-k.done
	return nil
}
