package kafka_consumer

import (
	"context"
	"crypto/tls"
	"fmt"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/IBM/sarama"
	"github.com/golang/glog"
)

type kafkaTopicStats struct {
	kafkaMessageNilTotal        atomic.Int64
	kafkaMessagesReceivedTotal  atomic.Int64
	kafkaMessagesExpiredTotal   atomic.Int64
	kafkaMessagesProcessedTotal atomic.Int64
	kafkaMessagesFailedTotal    atomic.Int64
}

type kafkaConsumerStats struct {
	kafkaMessageNilTotal        atomic.Int64
	kafkaMessagesReceivedTotal  atomic.Int64
	kafkaMessagesExpiredTotal   atomic.Int64
	kafkaMessagesProcessedTotal atomic.Int64
	kafkaMessagesFailedTotal    atomic.Int64
	kafkaMessageAgeMaxSeconds   atomic.Int64
}

type KafkaTopicStats struct {
	KafkaMessageNilTotal        int64 `json:"kafka_message_nil_total"`
	KafkaMessagesReceivedTotal  int64 `json:"kafka_messages_received_total"`
	KafkaMessagesExpiredTotal   int64 `json:"kafka_messages_expired_total"`
	KafkaMessagesProcessedTotal int64 `json:"kafka_messages_processed_total"`
	KafkaMessagesFailedTotal    int64 `json:"kafka_messages_failed_total"`
}

type KafkaConsumerStats struct {
	KafkaMessageNilTotal        int64 `json:"kafka_message_nil_total"`
	KafkaMessagesReceivedTotal  int64 `json:"kafka_messages_received_total"`
	KafkaMessagesExpiredTotal   int64 `json:"kafka_messages_expired_total"`
	KafkaMessagesProcessedTotal int64 `json:"kafka_messages_processed_total"`
	KafkaMessagesFailedTotal    int64 `json:"kafka_messages_failed_total"`
	KafkaMessageAgeMaxSeconds   int64 `json:"kafka_message_age_max_seconds"`
}

type ObservedKafkaMessage struct {
	Timestamp time.Time
	Topic     string
	Partition int32
	Offset    int64
	Body      map[string]any
	Raw       []byte
}

type KafkaConsumerConfig struct {
	Brokers        []string `yaml:"brokers"`
	ConsumerGroups []string `yaml:"consumer-groups"`
	Topics         []string `yaml:"topics"`
}

type TopicDescr struct {
	Name         string
	BatchChannel chan []Message
}

// KafkaConsumer is an improved Kafka consumer with predictable memory usage
type KafkaConsumer interface {
	Start()
	Stop()
	GetTopics() []TopicDescr
	GetConsumerStats() *KafkaConsumerStats
	GetTopicStats(topic string) (*KafkaTopicStats, bool)
}

var _ KafkaConsumer = &consumer{}

type consumer struct {
	ctx              context.Context
	cancel           context.CancelFunc
	wg               sync.WaitGroup
	consumerGroup    sarama.ConsumerGroup
	topics           []TopicDescr
	config           *sarama.Config
	brokers          []string
	groupID          string
	mtx              sync.Mutex
	ready            chan struct{} // Signals when consumer group is ready
	maxMessageAge    time.Duration
	reliableDelivery bool
	consumerStats    kafkaConsumerStats
	topicStats       map[string]*kafkaTopicStats
}

func (c *consumer) GetTopics() []TopicDescr {
	return c.topics
}

func (c *consumer) GetTopicStats(topic string) (*KafkaTopicStats, bool) {
	if stats, ok := c.topicStats[topic]; ok {
		return &KafkaTopicStats{
			KafkaMessageNilTotal:        stats.kafkaMessageNilTotal.Load(),
			KafkaMessagesReceivedTotal:  stats.kafkaMessagesReceivedTotal.Load(),
			KafkaMessagesExpiredTotal:   stats.kafkaMessagesExpiredTotal.Load(),
			KafkaMessagesProcessedTotal: stats.kafkaMessagesProcessedTotal.Load(),
			KafkaMessagesFailedTotal:    stats.kafkaMessagesFailedTotal.Load(),
		}, true
	}
	return nil, false
}

func (c *consumer) GetConsumerStats() *KafkaConsumerStats {
	return &KafkaConsumerStats{
		KafkaMessageNilTotal:        c.consumerStats.kafkaMessageNilTotal.Load(),
		KafkaMessagesReceivedTotal:  c.consumerStats.kafkaMessagesReceivedTotal.Load(),
		KafkaMessagesExpiredTotal:   c.consumerStats.kafkaMessagesExpiredTotal.Load(),
		KafkaMessagesProcessedTotal: c.consumerStats.kafkaMessagesProcessedTotal.Load(),
		KafkaMessagesFailedTotal:    c.consumerStats.kafkaMessagesFailedTotal.Load(),
		KafkaMessageAgeMaxSeconds:   c.consumerStats.kafkaMessageAgeMaxSeconds.Load(),
	}
}

// Retry constants for exponential backoff when connecting to the Kafka broker.
const (
	retryInitialInterval = 2 * time.Second
	retryMaxInterval     = 60 * time.Second
	retryMultiplier      = 2.0

	workersPerTopic = 1

	// Work channel buffer per topic - large buffer for burst absorption
	// Acts as elastic queue between fast Kafka and slower DB writes
	// At ~500 bytes/msg: 10,000 msgs = ~5MB per topic
	workChannelBuffer = 10000

	// batch size - sweet spot for bulk writes (500-1000 documents)
	// Balances throughput (larger is faster) vs latency (smaller is more responsive)
	batchSize = 500

	// batch timeout - flush partial batches to maintain low latency
	// Even during slow message flow, don't wait more than 100ms
	batchTimeout = 100 * time.Millisecond

	// Retry interval when partition is not ready
	partitionRetryInterval = 200 * time.Millisecond

	// Graceful shutdown timeout
	shutdownTimeout = 30 * time.Second

	// Maximum time Start waits for Sarama to call Setup for the first session.
	startupReadyTimeout = 30 * time.Second
)

type kafkaConsumerOptions struct {
	maxMessageAge    time.Duration
	reliableDelivery bool
	tlsConfig        *tls.Config
}

type KafkaConsumerOption func(*kafkaConsumerOptions) error

// NewKafkaConsumer creates an improved Kafka consumer with bounded memory usage.
// If the broker is unreachable it retries with exponential backoff (up to 60 s) instead
// of returning an error immediately, keeping the application alive.
// The retry loop is aborted when ctx is cancelled (e.g. on SIGINT during startup).
func NewKafkaConsumer(
	ctx context.Context,
	name string,
	groupID string,
	cfg *KafkaConsumerConfig,
) (KafkaConsumer, error) {
	return NewKafkaConsumerWithOpts(ctx, name, groupID, cfg)
}

func WithMaxMessageAge(age time.Duration) KafkaConsumerOption {
	return func(opts *kafkaConsumerOptions) error {
		if age <= 0 {
			return fmt.Errorf("maximum message age must be positive: %s", age)
		}

		opts.maxMessageAge = age
		return nil
	}
}

func WithReliableDelivery(reliable bool) KafkaConsumerOption {
	return func(opts *kafkaConsumerOptions) error {
		opts.reliableDelivery = reliable
		return nil
	}
}

func WithTLSConfig(tlsConfig *tls.Config) KafkaConsumerOption {
	return func(opts *kafkaConsumerOptions) error {
		if tlsConfig == nil {
			return fmt.Errorf("TLS config cannot be nil")
		}
		opts.tlsConfig = tlsConfig.Clone()
		return nil
	}
}

func applyKafkaConsumerOptions(opts ...KafkaConsumerOption) (kafkaConsumerOptions, error) {
	options := kafkaConsumerOptions{
		reliableDelivery: false,
		tlsConfig:        nil,
	}
	for _, option := range opts {
		if option == nil {
			return kafkaConsumerOptions{}, fmt.Errorf("kafka consumer option is nil")
		}
		if err := option(&options); err != nil {
			return kafkaConsumerOptions{}, fmt.Errorf("invalid Kafka consumer option: %w", err)
		}
	}

	return options, nil
}

func NewKafkaConsumerWithOpts(ctx context.Context, name string, groupID string, cfg *KafkaConsumerConfig, opts ...KafkaConsumerOption) (KafkaConsumer, error) {
	options, err := applyKafkaConsumerOptions(opts...)
	if err != nil {
		return nil, err
	}

	config := sarama.NewConfig()
	// Generate unique client ID (auto-seeded rand in Go 1.20+)
	config.ClientID = groupID + "_" + strconv.Itoa(rand.Intn(100000))
	config.Consumer.Return.Errors = true
	config.Version = sarama.V3_0_0_0

	// Network configuration for Kubernetes NodePort / NAT environments
	// KeepAlive prevents idle connection timeouts (common with K8s NodePort ~10min timeout)
	// Short timeouts help detect connection failures faster and reconnect
	config.Net.DialTimeout = 10 * time.Second
	config.Net.ReadTimeout = 10 * time.Second
	config.Net.WriteTimeout = 10 * time.Second
	config.Net.KeepAlive = 30 * time.Second // Prevent idle connection timeouts

	// Metadata refresh to handle broker address changes
	// Important: If Kafka returns internal cluster IPs in metadata, connection will fail
	// Ensure Kafka's advertised.listeners uses externally routable addresses
	config.Metadata.Retry.Max = 3
	config.Metadata.Retry.Backoff = 250 * time.Millisecond
	config.Metadata.RefreshFrequency = 5 * time.Minute // Periodic refresh

	// Consumer-specific settings
	config.Consumer.Fetch.Default = 1024 * 1024         // 1MB default fetch
	config.Consumer.MaxProcessingTime = 1 * time.Minute // Max time to process a batch
	config.ChannelBufferSize = 1000                     // Internal Sarama buffer

	// Consumer group configuration for offset management
	config.Consumer.Group.Rebalance.GroupStrategies = []sarama.BalanceStrategy{sarama.NewBalanceStrategyRoundRobin()}
	config.Consumer.Offsets.Initial = sarama.OffsetOldest // Start from beginning for new consumers
	config.Consumer.Offsets.AutoCommit.Enable = true      // Auto-commit offsets
	config.Consumer.Offsets.AutoCommit.Interval = 1 * time.Second
	if options.tlsConfig != nil {
		config.Net.TLS.Enable = true
		config.Net.TLS.Config = options.tlsConfig.Clone()
	}

	// Retry loop with exponential backoff: keeps the application alive while the Kafka
	// broker is temporarily unavailable (e.g. rolling restart, startup ordering in Kubernetes).
	var consumerGroup sarama.ConsumerGroup
	delay := retryInitialInterval
	for attempt := 1; ; attempt++ {
		var err error
		consumerGroup, err = sarama.NewConsumerGroup(cfg.Brokers, groupID, config)
		if err == nil {
			break
		}
		glog.Warningf("Kafka consumer group creation attempt %d failed: %v, retrying in %v", attempt, err, delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		delay = time.Duration(float64(delay) * retryMultiplier)
		if delay > retryMaxInterval {
			delay = retryMaxInterval
		}
	}
	consumerCtx, cancel := context.WithCancel(ctx)

	c := &consumer{
		ctx:              consumerCtx,
		cancel:           cancel,
		consumerGroup:    consumerGroup,
		brokers:          cfg.Brokers,
		groupID:          groupID,
		config:           config,
		maxMessageAge:    options.maxMessageAge,
		reliableDelivery: options.reliableDelivery,
		topicStats:       make(map[string]*kafkaTopicStats),
		consumerStats: kafkaConsumerStats{
			kafkaMessagesReceivedTotal:  atomic.Int64{},
			kafkaMessageAgeMaxSeconds:   atomic.Int64{},
			kafkaMessagesExpiredTotal:   atomic.Int64{},
			kafkaMessagesProcessedTotal: atomic.Int64{},
			kafkaMessagesFailedTotal:    atomic.Int64{},
		},
	}
	c.topics = make([]TopicDescr, len(cfg.Topics))
	for i := 0; i < len(cfg.Topics); i++ {
		c.topics[i] = TopicDescr{
			Name:         cfg.Topics[i],
			BatchChannel: make(chan []Message, workChannelBuffer),
		}
		c.topicStats[c.topics[i].Name] = &kafkaTopicStats{
			kafkaMessagesReceivedTotal:  atomic.Int64{},
			kafkaMessagesExpiredTotal:   atomic.Int64{},
			kafkaMessagesProcessedTotal: atomic.Int64{},
			kafkaMessagesFailedTotal:    atomic.Int64{},
		}
	}

	return c, nil
}

func isMessageExpired(timestamp time.Time, maxAge time.Duration, now time.Time) bool {
	return maxAge > 0 && !timestamp.IsZero() && timestamp.Before(now.Add(-maxAge))
}

func updateMaxMessageAge(maxAgeSeconds *atomic.Int64, timestamp, now time.Time) {
	if timestamp.IsZero() || !timestamp.Before(now) {
		return
	}

	ageSeconds := int64(now.Sub(timestamp) / time.Second)
	for {
		currentMax := maxAgeSeconds.Load()
		if ageSeconds <= currentMax || maxAgeSeconds.CompareAndSwap(currentMax, ageSeconds) {
			return
		}
	}
}

// consumerGroupHandler implements sarama.ConsumerGroupHandler for consumer group processing
type consumerGroupHandler struct {
	consumer *consumer
}

// Setup is run at the beginning of a new session, before ConsumeClaim
func (h *consumerGroupHandler) Setup(sarama.ConsumerGroupSession) error {
	// Mark the consumer as ready
	h.consumer.signalReady()
	return nil
}

// Cleanup is run at the end of a session, once all ConsumeClaim goroutines have exited
func (h *consumerGroupHandler) Cleanup(sarama.ConsumerGroupSession) error {
	return nil
}

type Message struct {
	Msg   *sarama.ConsumerMessage
	AckCh chan error
}

type AckResult struct {
	Msg *sarama.ConsumerMessage
	Err error
}

type ConsumerMessageStatus uint8

const (
	ConsumerMessageStatusCompleted ConsumerMessageStatus = iota
	ConsumerMessageStatusProcessing
	ConsumerMessageStatusFailed
)

type queueItem struct {
	msg    *sarama.ConsumerMessage
	status ConsumerMessageStatus
}

type messagesQueue struct {
	items       []queueItem
	enqueueSlot int
	dequeueSlot int
	usedSlots   int
	queueIndex  map[int64]int
}

func markCompletedMsg(queue *messagesQueue, idx int, session sarama.ConsumerGroupSession) {
	queue.items[idx].status = ConsumerMessageStatusCompleted
	var lastCompleted *sarama.ConsumerMessage
	for queue.usedSlots > 0 && queue.items[queue.dequeueSlot].status == ConsumerMessageStatusCompleted {
		lastCompleted = queue.items[queue.dequeueSlot].msg
		delete(queue.queueIndex, lastCompleted.Offset)
		queue.items[queue.dequeueSlot] = queueItem{}
		queue.dequeueSlot = (queue.dequeueSlot + 1) % len(queue.items)
		queue.usedSlots--
	}

	if lastCompleted != nil {
		session.MarkMessage(lastCompleted, "")
	}
}

// ConsumeClaim must start a consumer loop of ConsumerGroupClaim's Messages().
// This replaces the old topicReader + workerBatched pattern with consumer group support
func (h *consumerGroupHandler) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	topic := claim.Topic()

	// Find the topic processor for this topic
	var topicCfg TopicDescr
	for _, t := range h.consumer.topics {
		if t.Name == topic {
			topicCfg = t
			break
		}
	}

	if glog.V(6) {
		glog.Infof("Starting consumer for topic %s, partition %d", topic, claim.Partition())
	}

	// Create work channel with buffer
	workCh := make(chan Message, workChannelBuffer)
	ackResult := make(chan AckResult, workChannelBuffer)
	// Start fixed worker pool for this partition
	workerWg := &sync.WaitGroup{}
	for i := 0; i < workersPerTopic; i++ {
		workerWg.Add(1)
		go h.consumer.workerBatched(i, topicCfg, workCh, workerWg, session)
	}

	var queue *messagesQueue
	if h.consumer.reliableDelivery {
		queue = &messagesQueue{
			items:       make([]queueItem, workChannelBuffer),
			enqueueSlot: 0,
			dequeueSlot: 0,
			usedSlots:   0,
			queueIndex:  make(map[int64]int),
		}
	}

	// Defer cleanup
	defer func() {
		close(workCh)
		workerWg.Wait()
		if glog.V(6) {
			glog.Infof("Consumer for topic %s partition %d stopped", topic, claim.Partition())
		}
	}()

	// Main message consumption loop
	// NOTE: Do not move the code below to a goroutine. The ConsumeClaim method
	// should return when the session ends to allow rebalancing
	claimMessages := claim.Messages()
	for {
		if h.consumer.reliableDelivery && queue != nil {
			if queue.usedSlots == workChannelBuffer {
				// Queue is full, need to wait or handle overflow
				// Need disable <-claim.Messages() channel temporarily to prevent reading more messages
				claimMessages = nil
			} else {
				claimMessages = claim.Messages()
			}
		}

		select {
		case ack := <-ackResult:
			if ack.Err != nil {
				// Message processing failed
				h.consumer.consumerStats.kafkaMessagesFailedTotal.Add(1)
				if _, ok := h.consumer.topicStats[topic]; ok {
					h.consumer.topicStats[topic].kafkaMessagesFailedTotal.Add(1)
				}
				glog.Errorf("Worker failed to process message for topic %s partition %d offset %d: %v", topic, ack.Msg.Partition, ack.Msg.Offset, ack.Err)
				if h.consumer.reliableDelivery {
					if idx, ok := queue.queueIndex[ack.Msg.Offset]; ok {
						queue.items[idx].status = ConsumerMessageStatusFailed
					} else {
						glog.Errorf("Acknowledged message not found in queue: offset=%d", ack.Msg.Offset)
					}
					continue
				}
				if !h.consumer.reliableDelivery {
					session.MarkMessage(ack.Msg, ack.Err.Error())
				}
			} else {
				// Message processing succeeded
				h.consumer.consumerStats.kafkaMessagesProcessedTotal.Add(1)
				if _, ok := h.consumer.topicStats[topic]; ok {
					h.consumer.topicStats[topic].kafkaMessagesProcessedTotal.Add(1)
				}
				if glog.V(6) {
					glog.Infof("Worker successfully processed message for topic %s partition %d offset %d", topic, ack.Msg.Partition, ack.Msg.Offset)
				}
				if h.consumer.reliableDelivery {
					// Remove message from the queue and update the index
					if idx, ok := queue.queueIndex[ack.Msg.Offset]; ok {
						markCompletedMsg(queue, idx, session)
					} else {
						glog.Errorf("Acknowledged message not found in queue: offset=%d", ack.Msg.Offset)
					}
					if queue.usedSlots < workChannelBuffer {
						claimMessages = claim.Messages()
					}
					continue
				}
				session.MarkMessage(ack.Msg, "")
			}
		case msg, ok := <-claimMessages:
			if !ok {
				return nil
			}
			if msg == nil {
				h.consumer.consumerStats.kafkaMessageNilTotal.Add(1)
				if _, ok := h.consumer.topicStats[topic]; ok {
					h.consumer.topicStats[topic].kafkaMessageNilTotal.Add(1)
				}
				return nil
			}
			h.consumer.consumerStats.kafkaMessagesReceivedTotal.Add(1)
			if _, ok := h.consumer.topicStats[topic]; ok {
				h.consumer.topicStats[topic].kafkaMessagesReceivedTotal.Add(1)
			}
			now := time.Now()
			updateMaxMessageAge(&h.consumer.consumerStats.kafkaMessageAgeMaxSeconds, msg.Timestamp, now)
			if isMessageExpired(msg.Timestamp, h.consumer.maxMessageAge, now) {
				h.consumer.consumerStats.kafkaMessagesExpiredTotal.Add(1)
				if _, ok := h.consumer.topicStats[topic]; ok {
					h.consumer.topicStats[topic].kafkaMessagesExpiredTotal.Add(1)
				}
				if h.consumer.reliableDelivery {
					// Add message to the queue and update the index
					queue.items[queue.enqueueSlot] = queueItem{msg: msg, status: ConsumerMessageStatusCompleted}
					queue.queueIndex[msg.Offset] = queue.enqueueSlot
					slot := queue.enqueueSlot
					queue.enqueueSlot = (queue.enqueueSlot + 1) % workChannelBuffer
					queue.usedSlots++
					// Mark the message as completed immediately since it has expired
					markCompletedMsg(queue, slot, session)
					if queue.usedSlots < workChannelBuffer {
						claimMessages = claim.Messages()
					}
					continue
				}
				session.MarkMessage(msg, "expired")
				continue
			}
			if glog.V(6) {
				glog.Infof("Received message from topic %s: partition=%d offset=%d size=%d",
					topic, msg.Partition, msg.Offset, len(msg.Value))
			}

			// Send message to worker pool
			m := Message{Msg: msg, AckCh: make(chan error, 1)}
			if h.consumer.reliableDelivery {
				// Add message to the queue and update the index
				queue.items[queue.enqueueSlot] = queueItem{msg: m.Msg, status: ConsumerMessageStatusProcessing}
				queue.queueIndex[m.Msg.Offset] = queue.enqueueSlot
				queue.enqueueSlot = (queue.enqueueSlot + 1) % workChannelBuffer
				queue.usedSlots++
			}
			if h.consumer.reliableDelivery && queue != nil {
				if queue.usedSlots == workChannelBuffer {
					// Queue is full, need to wait or handle overflow
					// Need disable <-claim.Messages() channel temporarily to prevent reading more messages
					claimMessages = nil
				} else {
					claimMessages = claim.Messages()
				}
			}

			select {
			case workCh <- m:
				// Message sent to worker

				// Mark message as processed (consumer group will commit this offset)
				// This happens automatically when the session commits, but we mark it here

				// For now, wait uncoditionally for ack from the worker before marking the message. This ensures we don't mark messages as processed until they have been handled.
				go func(m Message) {
					select {
					case err := <-m.AckCh:
						ackResult <- AckResult{Msg: m.Msg, Err: err}
					case <-session.Context().Done():
						return
					}
				}(m)

			case <-session.Context().Done():
				return nil
			}

		case <-session.Context().Done():
			return nil
		}
	}
}

func (c *consumer) ensureReadyChannel() chan struct{} {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	if c.ready == nil {
		c.ready = make(chan struct{})
	}
	return c.ready
}

func (c *consumer) signalReady() {
	c.mtx.Lock()
	ch := c.ready
	c.ready = nil
	c.mtx.Unlock()

	if ch != nil {
		close(ch)
	}
}

func (c *consumer) Start() {
	if glog.V(6) {
		glog.Infof("Starting Kafka consumer group %s for %d topics", c.groupID, len(c.topics))
	}

	// Get topic names
	topicNames := make([]string, len(c.topics))
	for i, t := range c.topics {
		topicNames[i] = t.Name
	}

	// Create handler
	handler := &consumerGroupHandler{consumer: c}

	// Start consumer group consumption in a goroutine
	// Consumer groups handle partition assignment and rebalancing automatically
	c.wg.Add(1)
	ready := c.ensureReadyChannel()
	go func() {
		defer c.wg.Done()
		for {
			// Consume will automatically handle rebalancing.
			// It blocks until the session ends (cancel or error).
			if err := c.consumerGroup.Consume(c.ctx, topicNames, handler); err != nil {
				glog.Errorf("Consumer group error: %v", err)
			}

			// Check if context was cancelled, signaling that the consumer should stop.
			if c.ctx.Err() != nil {
				if glog.V(6) {
					glog.Info("Consumer group stopped")
				}
				return
			}
			c.ensureReadyChannel()
		}
	}()

	// Await till the consumer has been set up
	select {
	case <-ready:
		if glog.V(6) {
			glog.Infof("Kafka consumer group ready and consuming")
		}
	case <-time.After(startupReadyTimeout):
		glog.Warningf("Kafka consumer group did not become ready within %v; consume loop will continue retrying in the background", startupReadyTimeout)
		return
	case <-c.ctx.Done():
		if glog.V(6) {
			glog.Infof("Kafka consumer startup canceled before ready")
		}
		return
	}
}

func (c *consumer) Stop() {
	if glog.V(6) {
		glog.Info("Stopping Kafka consumer group...")
	}

	// Step 1: Cancel context to ask Consume() loop to stop.
	c.cancel()

	// Step 2: Close the consumer group early. In practice this helps unblock
	// Consume() promptly on shutdown instead of waiting for the consume loop to
	// notice context cancellation on its own.
	if err := c.consumerGroup.Close(); err != nil {
		glog.Errorf("Error closing consumer group: %v", err)
	} else {
		if glog.V(6) {
			glog.Info("Consumer group closed successfully")
		}
	}

	// Step 3: Wait for consumer group loop to finish with timeout.
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		if glog.V(6) {
			glog.Info("Consumer group loop stopped gracefully")
		}
	case <-time.After(shutdownTimeout):
		glog.Warning("Shutdown timeout exceeded for consumer group loop")
	}
}

// workerBatched accumulates messages into batches for bulk writes
// Flushes when batch is full or timeout expires (ensures low latency)
func (c *consumer) workerBatched(id int, topicCfg TopicDescr, workCh <-chan Message, wg *sync.WaitGroup, session sarama.ConsumerGroupSession) {
	defer wg.Done()

	batch := make([]Message, 0, batchSize)
	ticker := time.NewTicker(batchTimeout)
	defer ticker.Stop()

	flush := func(session sarama.ConsumerGroupSession) {
		if len(batch) == 0 || session.Context().Err() != nil {
			return
		}

		// Create a copy of the batch to send
		batchCopy := make([]Message, len(batch))
		copy(batchCopy, batch)

		// Send batch to topic channel for bulk insert
		select {
		case topicCfg.BatchChannel <- batchCopy:
			// Successfully delivered batch
			if glog.V(6) {
				glog.Infof("Worker %d: flushed batch of %d messages for topic %s", id, len(batch), topicCfg.Name)
			}
			batch = batch[:0] // Reset batch
		case <-c.ctx.Done():
			return
		case <-session.Context().Done():
			return
		}
	}

	for {
		select {
		case <-session.Context().Done():
			return
		case msg, ok := <-workCh:
			if !ok {
				// Work channel closed, flush remaining and exit
				flush(session)
				return
			}

			batch = append(batch, msg)
			if glog.V(6) {
				glog.Infof("Worker %d: received message for topic %s, batch size now %d", id, topicCfg.Name, len(batch))
			}
			// Flush when batch reaches target size
			if len(batch) >= batchSize {
				flush(session)
			}

		case <-ticker.C:
			// Flush partial batch on timeout (ensures low latency even during slow flow)
			flush(session)

		case <-c.ctx.Done():
			flush(session)
			return
		}
	}
}
