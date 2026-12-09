package kafka_consumer

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/IBM/sarama"
)

func TestApplyKafkaConsumerOptions(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		opts, err := applyKafkaConsumerOptions()
		if err != nil {
			t.Fatalf("applyKafkaConsumerOptions() error = %v", err)
		}
		if opts.reliableDelivery {
			t.Fatal("reliable delivery enabled by default")
		}
		if opts.maxMessageAge != 0 {
			t.Fatalf("maxMessageAge = %s, want disabled", opts.maxMessageAge)
		}
		if opts.tlsConfig != nil {
			t.Fatalf("tlsConfig = %v, want nil when TLS is not configured", opts.tlsConfig)
		}
	})

	t.Run("reliable delivery", func(t *testing.T) {
		opts, err := applyKafkaConsumerOptions(WithReliableDelivery(true))
		if err != nil || !opts.reliableDelivery {
			t.Fatalf("reliable delivery = %t, error = %v, want enabled without error", opts.reliableDelivery, err)
		}
	})

	t.Run("maximum message age", func(t *testing.T) {
		opts, err := applyKafkaConsumerOptions(WithMaxMessageAge(5 * time.Minute))
		if err != nil {
			t.Fatalf("applyKafkaConsumerOptions() error = %v", err)
		}
		if opts.maxMessageAge != 5*time.Minute {
			t.Fatalf("maxMessageAge = %s, want 5m", opts.maxMessageAge)
		}
	})

	for _, age := range []time.Duration{0, -time.Second} {
		t.Run("reject "+age.String(), func(t *testing.T) {
			_, err := applyKafkaConsumerOptions(WithMaxMessageAge(age))
			if err == nil || !strings.Contains(err.Error(), "must be positive") {
				t.Fatalf("applyKafkaConsumerOptions() error = %v, want positive-age error", err)
			}
		})
	}

	t.Run("TLS config is cloned", func(t *testing.T) {
		original := &tls.Config{
			ServerName: "kafka.example.test",
			MinVersion: tls.VersionTLS12,
		}

		opts, err := applyKafkaConsumerOptions(WithTLSConfig(original))
		if err != nil {
			t.Fatalf("applyKafkaConsumerOptions() error = %v", err)
		}
		if opts.tlsConfig == nil {
			t.Fatal("tlsConfig is nil, want cloned config")
		}
		if opts.tlsConfig == original {
			t.Fatal("tlsConfig points to caller config, want clone")
		}
		if opts.tlsConfig.ServerName != original.ServerName || opts.tlsConfig.MinVersion != original.MinVersion {
			t.Fatalf("cloned tlsConfig = %+v, want ServerName %q and MinVersion %#x", opts.tlsConfig, original.ServerName, original.MinVersion)
		}

		original.ServerName = "changed.example.test"
		original.MinVersion = tls.VersionTLS13
		if opts.tlsConfig.ServerName != "kafka.example.test" || opts.tlsConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("stored tlsConfig changed after caller mutation: %+v", opts.tlsConfig)
		}
	})

	t.Run("reject nil TLS config", func(t *testing.T) {
		_, err := applyKafkaConsumerOptions(WithTLSConfig(nil))
		if err == nil || !strings.Contains(err.Error(), "TLS config cannot be nil") {
			t.Fatalf("applyKafkaConsumerOptions() error = %v, want clear nil TLS config error", err)
		}
	})

	t.Run("nil option", func(t *testing.T) {
		_, err := applyKafkaConsumerOptions(nil)
		if err == nil || !strings.Contains(err.Error(), "option is nil") {
			t.Fatalf("applyKafkaConsumerOptions() error = %v, want nil-option error", err)
		}
	})
}

func TestIsMessageExpired(t *testing.T) {
	now := time.Date(2026, time.September, 22, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		timestamp   time.Time
		maxAge      time.Duration
		wantExpired bool
	}{
		{name: "older than maximum age", timestamp: now.Add(-5*time.Minute - time.Nanosecond), maxAge: 5 * time.Minute, wantExpired: true},
		{name: "exactly at cutoff", timestamp: now.Add(-5 * time.Minute), maxAge: 5 * time.Minute},
		{name: "newer than cutoff", timestamp: now.Add(-time.Minute), maxAge: 5 * time.Minute},
		{name: "future timestamp", timestamp: now.Add(time.Minute), maxAge: 5 * time.Minute},
		{name: "zero timestamp", maxAge: 5 * time.Minute},
		{name: "filter disabled", timestamp: now.Add(-time.Hour)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isMessageExpired(tt.timestamp, tt.maxAge, now); got != tt.wantExpired {
				t.Fatalf("isMessageExpired() = %t, want %t", got, tt.wantExpired)
			}
		})
	}
}

func TestUpdateMaxMessageAge(t *testing.T) {
	now := time.Date(2026, time.September, 22, 12, 0, 0, 0, time.UTC)
	var maxAgeSeconds atomic.Int64

	updateMaxMessageAge(&maxAgeSeconds, time.Time{}, now)
	updateMaxMessageAge(&maxAgeSeconds, now.Add(time.Minute), now)
	if got := maxAgeSeconds.Load(); got != 0 {
		t.Fatalf("maximum message age after zero and future timestamps = %d, want 0", got)
	}

	updateMaxMessageAge(&maxAgeSeconds, now.Add(-10*time.Second), now)
	if got := maxAgeSeconds.Load(); got != 10 {
		t.Fatalf("maximum message age = %d, want 10", got)
	}

	updateMaxMessageAge(&maxAgeSeconds, now.Add(-5*time.Second), now)
	if got := maxAgeSeconds.Load(); got != 10 {
		t.Fatalf("maximum message age after newer message = %d, want 10", got)
	}

	updateMaxMessageAge(&maxAgeSeconds, now.Add(-20*time.Second), now)
	if got := maxAgeSeconds.Load(); got != 20 {
		t.Fatalf("maximum message age after older message = %d, want 20", got)
	}
}

func TestConsumeClaimSkipsExpiredMessage(t *testing.T) {
	now := time.Now()
	msg := &sarama.ConsumerMessage{
		Topic:     "routes",
		Partition: 2,
		Offset:    41,
		Timestamp: now.Add(-10 * time.Minute),
		Value:     []byte("expired"),
	}
	messages := make(chan *sarama.ConsumerMessage, 1)
	messages <- msg
	close(messages)

	consumerCtx, cancelConsumer := context.WithCancel(context.Background())
	defer cancelConsumer()
	batchCh := make(chan []Message, 1)
	handler := &consumerGroupHandler{consumer: &consumer{
		ctx:           consumerCtx,
		maxMessageAge: 5 * time.Minute,
		topics: []TopicDescr{{
			Name:         "routes",
			BatchChannel: batchCh,
		}},
	}}
	session := newFakeConsumerGroupSession(context.Background())
	claim := &fakeConsumerGroupClaim{topic: "routes", partition: 2, messages: messages}

	if err := handler.ConsumeClaim(session, claim); err != nil {
		t.Fatalf("ConsumeClaim() error = %v", err)
	}

	marked := session.markedMessages()
	if len(marked) != 1 {
		t.Fatalf("marked messages = %d, want 1", len(marked))
	}
	if marked[0].message != msg || marked[0].metadata != "expired" {
		t.Fatalf("marked message = %+v, want expired offset %d", marked[0], msg.Offset)
	}
	select {
	case batch := <-batchCh:
		t.Fatalf("expired message reached batch queue: %+v", batch)
	default:
	}
}

func TestConsumeClaimProcessesNonExpiredMessages(t *testing.T) {
	tests := []struct {
		name      string
		timestamp time.Time
		ackError  error
	}{
		{name: "fresh timestamp", timestamp: time.Now()},
		{name: "zero timestamp"},
		{name: "failed acknowledgment", timestamp: time.Now(), ackError: errors.New("processing failed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionCtx, cancelSession := context.WithCancel(context.Background())
			defer cancelSession()
			consumerCtx, cancelConsumer := context.WithCancel(context.Background())
			defer cancelConsumer()

			batchCh := make(chan []Message, 1)
			handler := &consumerGroupHandler{consumer: &consumer{
				ctx:           consumerCtx,
				maxMessageAge: 5 * time.Minute,
				topics: []TopicDescr{{
					Name:         "routes",
					BatchChannel: batchCh,
				}},
			}}
			session := newFakeConsumerGroupSession(sessionCtx)
			messages := make(chan *sarama.ConsumerMessage, 1)
			msg := &sarama.ConsumerMessage{
				Topic:     "routes",
				Partition: 1,
				Offset:    17,
				Timestamp: tt.timestamp,
				Value:     []byte("current"),
			}
			messages <- msg
			claim := &fakeConsumerGroupClaim{topic: "routes", partition: 1, messages: messages}
			done := make(chan error, 1)
			go func() {
				done <- handler.ConsumeClaim(session, claim)
			}()

			var batch []Message
			select {
			case batch = <-batchCh:
			case <-time.After(time.Second):
				t.Fatal("message did not reach batch queue")
			}
			if len(batch) != 1 || batch[0].Msg != msg {
				t.Fatalf("batch = %+v, want message offset %d", batch, msg.Offset)
			}
			batch[0].AckCh <- tt.ackError

			waitForMarkedMessages(t, session, 1)
			marked := session.markedMessages()
			wantMetadata := ""
			if tt.ackError != nil {
				wantMetadata = tt.ackError.Error()
			}
			if marked[0].message != msg || marked[0].metadata != wantMetadata {
				t.Fatalf("marked message = %+v, want offset %d with metadata %q", marked[0], msg.Offset, wantMetadata)
			}

			cancelSession()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("ConsumeClaim() error = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ConsumeClaim() did not stop after session cancellation")
			}
		})
	}
}

func TestConsumeClaimReliableIsolatesPartitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const topic = "routes"
		batches := make(chan []Message, 2)
		consumer := &consumer{
			ctx: ctx, reliableDelivery: true,
			topics: []TopicDescr{{Name: topic, BatchChannel: batches}},
		}
		handler := &consumerGroupHandler{consumer: consumer}
		session := newFakeConsumerGroupSession(ctx)
		done := make(chan error, 2)
		for partition := range int32(2) {
			messages := make(chan *sarama.ConsumerMessage, 1)
			messages <- &sarama.ConsumerMessage{Topic: topic, Partition: partition, Offset: 17}
			claim := &fakeConsumerGroupClaim{topic: topic, partition: partition, messages: messages}
			go func() { done <- handler.ConsumeClaim(session, claim) }()
		}

		var deliveries [2]Message
		for range deliveries {
			select {
			case batch := <-batches:
				if len(batch) != 1 {
					t.Fatalf("expected one message per partition, got %v", batch)
				}
				deliveries[batch[0].Msg.Partition] = batch[0]
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for both partition deliveries")
			}
		}
		if deliveries[0].Msg == nil || deliveries[1].Msg == nil {
			t.Fatal("expected one delivery from each partition")
		}

		deliveries[0].AckCh <- errors.New("failed on partition 0")
		synctest.Wait()
		deliveries[1].AckCh <- nil
		synctest.Wait()

		marks := session.markedMessages()
		if len(marks) != 1 || marks[0].message != deliveries[1].Msg {
			t.Fatalf("marks = %+v, want only partition 1 at offset 17", marks)
		}

		cancel()
		for range deliveries {
			if err := <-done; err != nil {
				t.Errorf("ConsumeClaim() error = %v", err)
			}
		}
	})
}

func TestConsumeClaimReliableAcknowledgments(t *testing.T) {
	tests := []struct {
		name      string
		headError error
	}{
		{name: "out-of-order completion drains through expired input"},
		{name: "failed head blocks later completions", headError: errors.New("publish failed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				batchCh := make(chan []Message, 3)
				consumer := &consumer{
					ctx:              ctx,
					reliableDelivery: true,
					maxMessageAge:    time.Minute,
					topics:           []TopicDescr{{Name: "routes", BatchChannel: batchCh}},
					topicStats:       map[string]*kafkaTopicStats{"routes": {}},
				}
				handler := &consumerGroupHandler{consumer: consumer}
				session := newFakeConsumerGroupSession(ctx)
				messages := make(chan *sarama.ConsumerMessage, 3)
				first := &sarama.ConsumerMessage{Topic: "routes", Partition: 2, Offset: 100}
				second := &sarama.ConsumerMessage{Topic: "routes", Partition: 2, Offset: 102}
				expired := &sarama.ConsumerMessage{Topic: "routes", Partition: 2, Offset: 105, Timestamp: time.Now().Add(-time.Hour)}
				messages <- first
				messages <- second
				messages <- expired

				claim := &fakeConsumerGroupClaim{topic: "routes", partition: 2, messages: messages}
				done := make(chan error, 1)
				go func() { done <- handler.ConsumeClaim(session, claim) }()

				var delivered []Message
				for len(delivered) < 2 {
					select {
					case batch := <-batchCh:
						delivered = append(delivered, batch...)
					case <-time.After(time.Second):
						t.Fatal("timed out waiting for the two fresh inputs")
					}
				}
				if len(delivered) != 2 || delivered[0].Msg != first || delivered[1].Msg != second {
					t.Fatalf("batches = %+v, want fresh inputs in partition order", delivered)
				}

				delivered[1].AckCh <- nil
				synctest.Wait()
				if marks := session.markedMessages(); len(marks) != 0 {
					t.Fatalf("marked offsets while head was pending: %+v", marks)
				}
				if got := consumer.GetConsumerStats().KafkaMessagesExpiredTotal; got != 1 {
					t.Fatalf("expired messages = %d, want 1", got)
				}
				if len(batchCh) != 0 {
					t.Fatal("expired input reached the batch channel")
				}

				delivered[0].AckCh <- tt.headError
				synctest.Wait()

				wantProcessed, wantFailed := int64(2), int64(0)
				marks := session.markedMessages()
				if tt.headError == nil {
					if len(marks) != 1 || marks[0].message != expired {
						t.Fatalf("marks = %+v, want a single mark for expired input %d", marks, expired.Offset)
					}
				} else {
					wantProcessed, wantFailed = 1, 1
					if len(marks) != 0 {
						t.Fatalf("marked offsets past failed head: %+v", marks)
					}
				}
				stats := consumer.GetConsumerStats()
				topic := consumer.topicStats["routes"]
				if stats.KafkaMessagesProcessedTotal != wantProcessed || stats.KafkaMessagesFailedTotal != wantFailed {
					t.Fatalf("consumer processed/failed = %d/%d, want %d/%d",
						stats.KafkaMessagesProcessedTotal, stats.KafkaMessagesFailedTotal, wantProcessed, wantFailed)
				}
				if processed, failed := topic.kafkaMessagesProcessedTotal.Load(), topic.kafkaMessagesFailedTotal.Load(); processed != wantProcessed || failed != wantFailed {
					t.Fatalf("topic processed/failed = %d/%d, want %d/%d", processed, failed, wantProcessed, wantFailed)
				}

				cancel()
				if err := <-done; err != nil {
					t.Fatalf("ConsumeClaim() error = %v", err)
				}
			})
		})
	}
}

func TestConsumeClaimReliableExpiredWraparound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	batchCh := make(chan []Message, 1)
	handler := &consumerGroupHandler{consumer: &consumer{
		ctx:              ctx,
		reliableDelivery: true,
		maxMessageAge:    time.Minute,
		topics:           []TopicDescr{{Name: "routes", BatchChannel: batchCh}},
	}}
	messages := make(chan *sarama.ConsumerMessage, workChannelBuffer+1)
	expiredAt := time.Now().Add(-time.Hour)
	for offset := 0; offset <= workChannelBuffer; offset++ {
		messages <- &sarama.ConsumerMessage{Topic: "routes", Partition: 2, Offset: int64(offset), Timestamp: expiredAt}
	}
	close(messages)

	session := newFakeConsumerGroupSession(ctx)
	claim := &fakeConsumerGroupClaim{topic: "routes", partition: 2, messages: messages}
	if err := handler.ConsumeClaim(session, claim); err != nil {
		t.Fatalf("ConsumeClaim() error = %v", err)
	}
	marks := session.markedMessages()
	if len(marks) != workChannelBuffer+1 || marks[len(marks)-1].message.Offset != workChannelBuffer {
		t.Fatalf("got %d marks, want %d through offset %d", len(marks), workChannelBuffer+1, workChannelBuffer)
	}
	if len(batchCh) != 0 {
		t.Fatal("expired inputs reached the batch channel")
	}
}

func TestConsumeClaimReliablePausesWhenWindowIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		batchCh := make(chan []Message, workChannelBuffer/batchSize+2)
		consumer := &consumer{
			ctx:              ctx,
			reliableDelivery: true,
			topics:           []TopicDescr{{Name: "routes", BatchChannel: batchCh}},
		}
		handler := &consumerGroupHandler{consumer: consumer}
		messages := make(chan *sarama.ConsumerMessage, workChannelBuffer+1)
		for offset := 0; offset <= workChannelBuffer; offset++ {
			messages <- &sarama.ConsumerMessage{Topic: "routes", Partition: 2, Offset: int64(offset)}
		}
		session := newFakeConsumerGroupSession(ctx)
		claim := &fakeConsumerGroupClaim{topic: "routes", partition: 2, messages: messages}
		done := make(chan error, 1)
		go func() { done <- handler.ConsumeClaim(session, claim) }()

		synctest.Wait()
		if got := consumer.GetConsumerStats().KafkaMessagesReceivedTotal; got != workChannelBuffer {
			t.Fatalf("inputs accepted without completions = %d, want %d", got, workChannelBuffer)
		}
		select {
		case batch := <-batchCh:
			batch[0].AckCh <- nil
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for the head input")
		}
		synctest.Wait()
		if got := consumer.GetConsumerStats().KafkaMessagesReceivedTotal; got != workChannelBuffer+1 {
			t.Fatalf("inputs accepted after releasing a slot = %d, want %d", got, workChannelBuffer+1)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("ConsumeClaim() error = %v", err)
		}
	})
}

func TestWorkerBatchedSessionCancellation(t *testing.T) {
	t.Run("already canceled with queued work", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		consumer := &consumer{ctx: context.Background(), reliableDelivery: true}
		session := newFakeConsumerGroupSession(ctx)
		for i := 0; i < 64; i++ {
			batchCh := make(chan []Message, 1)
			workCh := make(chan Message, 1)
			workCh <- Message{}
			close(workCh)
			var wg sync.WaitGroup
			wg.Add(1)
			consumer.workerBatched(0, TopicDescr{BatchChannel: batchCh}, workCh, &wg, session)
			if len(batchCh) != 0 {
				t.Fatal("worker flushed a batch after the session was canceled")
			}
		}
	})

	t.Run("cancellation during blocked send", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			consumer := &consumer{ctx: context.Background(), reliableDelivery: true}
			session := newFakeConsumerGroupSession(ctx)
			batchCh := make(chan []Message)
			workCh := make(chan Message, 1)
			workCh <- Message{}
			close(workCh)
			var wg sync.WaitGroup
			wg.Add(1)
			done := make(chan struct{})
			go func() {
				consumer.workerBatched(0, TopicDescr{BatchChannel: batchCh}, workCh, &wg, session)
				close(done)
			}()

			synctest.Wait()
			select {
			case <-done:
				t.Fatal("worker exited before cancellation")
			default:
			}

			cancel()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Error("worker remained blocked after cancellation")
				<-batchCh // Release the worker if the cancellation path regresses.
				<-done
			}
		})
	})
}

type markedMessage struct {
	message  *sarama.ConsumerMessage
	metadata string
}

type fakeConsumerGroupSession struct {
	ctx    context.Context
	mu     sync.Mutex
	marked []markedMessage
}

func newFakeConsumerGroupSession(ctx context.Context) *fakeConsumerGroupSession {
	return &fakeConsumerGroupSession{ctx: ctx}
}

func (s *fakeConsumerGroupSession) Claims() map[string][]int32               { return nil }
func (s *fakeConsumerGroupSession) MemberID() string                         { return "test-member" }
func (s *fakeConsumerGroupSession) GenerationID() int32                      { return 1 }
func (s *fakeConsumerGroupSession) MarkOffset(string, int32, int64, string)  {}
func (s *fakeConsumerGroupSession) Commit()                                  {}
func (s *fakeConsumerGroupSession) ResetOffset(string, int32, int64, string) {}
func (s *fakeConsumerGroupSession) Context() context.Context                 { return s.ctx }

func (s *fakeConsumerGroupSession) MarkMessage(msg *sarama.ConsumerMessage, metadata string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marked = append(s.marked, markedMessage{message: msg, metadata: metadata})
}

func (s *fakeConsumerGroupSession) markedMessages() []markedMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]markedMessage(nil), s.marked...)
}

type fakeConsumerGroupClaim struct {
	topic     string
	partition int32
	messages  <-chan *sarama.ConsumerMessage
}

func (c *fakeConsumerGroupClaim) Topic() string                            { return c.topic }
func (c *fakeConsumerGroupClaim) Partition() int32                         { return c.partition }
func (c *fakeConsumerGroupClaim) InitialOffset() int64                     { return 0 }
func (c *fakeConsumerGroupClaim) HighWaterMarkOffset() int64               { return 0 }
func (c *fakeConsumerGroupClaim) Messages() <-chan *sarama.ConsumerMessage { return c.messages }

func waitForMarkedMessages(t *testing.T, session *fakeConsumerGroupSession, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(session.markedMessages()) >= count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("marked messages = %d, want at least %d", len(session.markedMessages()), count)
}
