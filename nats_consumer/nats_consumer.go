package nats_consumer

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/golang/glog"
	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	MaxQueueCapacity       = 1024 * 1024
	DefaultQueueCapacity   = 1024 * 128
	MaxAckPending          = 1024
	DefaultAckPending      = 512
	MaxAckWait             = 30 * time.Second
	DefaultAckWait         = 10 * time.Second
	MaxDeliverAttempts     = 10
	DefaultDeliverAttempts = 5
	MaxMessageAgeLimit     = 24 * time.Hour
	DefaultMaxMessageAge   = 5 * time.Minute
)

var (
	natsTimeout   = time.Second
	waitReconnect = time.Second
	// stopTimeout bounds how long Stop waits for outstanding
	// acknowledgements.
	stopTimeout = 10 * time.Second
)

// maxReconnects bounds the reconnect attempts after a lost connection,
// waitReconnect apart: about 5 minutes. The connection then closes for good.
const maxReconnects = 300

const (
	// DefaultMaxPendingAcks is the default bound on publishes awaiting their
	// JetStream acknowledgement.
	DefaultMaxPendingAcks = 4096
	// DefaultAckTimeout is the default time a publish waits for its
	// acknowledgement before it is reported failed.
	DefaultAckTimeout = 30 * time.Second
)

type NATSConsumerConfig struct {
	// Servers lists NATS server URLs used for the client connection. Include
	// a port; for example []string{"nats://nats-1.example.net:4222"}.
	// Require at least one valid URL. Use tls:// only if supported by the
	// selected client setup; TLS configuration is supplied through an option.
	Servers []string `yaml:"servers"`

	// Stream is the JetStream stream that stores messages matching Topics.
	// It must be non-empty and must identify an existing
	// stream whose subjects cover the configured filters.
	Stream string `yaml:"stream"`

	// Durable is the stable JetStream durable consumer name used to resume
	// deliveries and acknowledgments after restart.
	// It must be non-empty and valid for the deployed NATS server. Keep it
	// stable across restarts; use a distinct name for an independent consumer.
	Durable string `yaml:"durable"`

	// Topics lists JetStream subject filters to consume. These are NATS
	// subjects, wildcards are allowed. Examples:
	// []string{"gobmp.parsed.ls_node", "gobmp.parsed.ls_srv6_sid"} or
	// []string{"gobmp.parsed.*"}. Require at least one non-empty, valid
	// filter, and define duplicate/overlap behavior during validation.
	Topics []string `yaml:"topics"`

	// QueueCapacity is the maximum number of batches buffered for each topic
	// before consumer-side backpressure applies. Example: 128. Require a
	// positive value and account for batch size and payload memory when
	// selecting a limit.
	QueueCapacity int `yaml:"queue-capacity"`

	// MaxAckPending limits deliveries that JetStream may have outstanding
	// without an acknowledgment for this durable consumer. Example: 1024.
	// Require a positive value; coordinate it with QueueCapacity, batch size,
	// processing latency, and AckWait to bound memory and redelivery pressure.
	MaxAckPending int `yaml:"max-ack-pending"`

	// AckWait is how long JetStream waits for an acknowledgment before it
	// considers an unacknowledged delivery eligible for redelivery. Example:
	// 30 * time.Second (YAML: "30s"). Require a positive duration long enough
	// for the expected batch and downstream processing time.
	AckWait time.Duration `yaml:"ack-wait"`

	// MaxDeliver is the maximum number of delivery attempts before JetStream
	// stops automatic redelivery. Example: 10; use -1 only if the supported
	// server/client semantics define it as unlimited. Validate against the
	// chosen policy and document how exhausted messages are surfaced.
	MaxDeliver int `yaml:"max-deliver"`

	MaxMessageAge time.Duration `yaml:"max-message-age"`

	// ReliableDelivery selects how messages are acknowledged. It is also
	// available as the WithReliableDelivery option, either one enables it.
	//
	// false (default): at most once. A message is acknowledged to JetStream as
	// soon as it has been handed to the topic's BatchChannel, before the
	// application processes it. Results sent on AckCh are ignored, a failed or
	// unprocessed message is never redelivered, and a crash loses whatever
	// the application had not finished. Throughput is highest and AckWait and
	// MaxAckPending hardly matter.
	//
	// true: at least once. A message is acknowledged only after the
	// application reports success on AckCh. An error result is negatively
	// acknowledged and redelivered after a delay, a missing result is left to
	// JetStream, which redelivers after AckWait, up to MaxDeliver attempts.
	// Duplicates are possible, so the application must be idempotent, and
	// AckWait must cover the time a batch waits in the BatchChannel plus its
	// processing time.
	//
	// In both modes AckCh is never nil and has room for one result, so the
	// application can always send exactly one result per message without
	// blocking.
	ReliableDelivery bool `yaml:"reliable-delivery"`
}

type TopicDescr struct {
	Name         string
	BatchChannel chan []Message
}

type Message struct {
	Msg jetstream.Msg
	// AckCh carries the application's single result for the message, nil on
	// success. It is buffered by one and never nil, sending never blocks. The
	// result only matters when reliable delivery is enabled.
	AckCh chan error
}

type natsConnectionState uint8

const (
	starting natsConnectionState = iota
	connected
	reconnecting
	stopping
	closed
)

type NATSConsumer interface {
	Start() error
	Stop()
	GetTopics() []TopicDescr
	GetConsumerStats() *NATSConsumerStats
	GetTopicStats(topic string) (*NATSTopicStats, bool)
}

var _ NATSConsumer = &consumer{}

type consumer struct {
	ctx              context.Context
	durable          string
	stream           string
	consumerStats    natsConsumerStats
	topicStats       map[string]*natsTopicStats
	topics           []TopicDescr
	options          *nats.Options
	wg               sync.WaitGroup
	mux              sync.Mutex
	nc               *nats.Conn
	js               jetstream.JetStream
	consumer         jetstream.Consumer
	consumers        map[string]jetstream.Consumer
	cancel           context.CancelFunc
	connectionState  chan natsConnectionState
	done             chan struct{}
	drainCh          chan struct{}
	oneStart         sync.Once
	startCalled      bool
	stopRequested    bool
	startupErr       error
	maxAckPending    int
	ackWait          time.Duration
	maxDeliver       int
	maxMessageAge    time.Duration
	reliableDelivery bool
}

func (c *consumer) loop() {
	var currentState natsConnectionState = starting
	for {
		select {
		case <-c.ctx.Done():
			c.finish()
			return
		case newState := <-c.connectionState:
			switch newState {
			case starting:
				if currentState != stopping && currentState != connected {
					glog.Infof("Consumer is starting")
					currentState = starting
				} else {
					glog.Infof("Consumer starting ignored due to stopping or closed state")
				}
			case connected:
				glog.Infof("Consumer connected")
				if currentState != stopping {
					currentState = connected
				} else {
					glog.Infof("Consumer connected ignored due to stopping or closed state")
				}
			case reconnecting:
				if currentState != stopping {
					currentState = reconnecting
					glog.Infof("Consumer reconnecting")
				} else {
					glog.Infof("Consumer reconnecting ignored due to stopping or closed state")
				}
			case stopping:
				// Stopping only closes the connection, the closed callback then
				// drives the final cleanup.
				currentState = stopping
				glog.Infof("Consumer stopping")
				c.mux.Lock()
				if c.nc != nil {
					// Processors stop fetching on drainCh (closed by Stop) and
					// finish resolving in-flight acks; only then drain the
					// connection so the acks can still be published.
					if !waitTimeout(&c.wg, stopTimeout) {
						c.consumerStats.natsDrainTimeoutsTotal.Add(1)
						glog.Warningf("Topic processors did not finish draining within %v", stopTimeout)
					}
					c.nc.Drain()
				}
				c.mux.Unlock()
			case closed:
				currentState = closed
				glog.Infof("Consumer closed")
				c.finish()
				return
			}
		}
	}
}

// finish is the final cleanup: it cancels the topic processors, waits for them,
// releases the connection state and signals done.
func (c *consumer) finish() {
	c.cancel()
	// Holding c.mux also waits out a concurrent Start, so every wg.Add has
	// happened before wg.Wait. The processors never take c.mux.
	c.mux.Lock()
	defer c.mux.Unlock()
	if !waitTimeout(&c.wg, stopTimeout) {
		c.consumerStats.natsStopTimeoutsTotal.Add(1)
		glog.Warningf("Topic processors did not stop within %v", stopTimeout)
	}
	if c.nc != nil {
		c.nc.Close()
		c.nc = nil
	}
	c.js = nil
	c.consumers = nil
	close(c.done)
}

func (c *consumer) Start() error {
	if c.options == nil {
		return fmt.Errorf("NATS connection options are not initialized")
	}
	c.mux.Lock()
	defer c.mux.Unlock()
	c.startCalled = true
	var err error
	var nc *nats.Conn
	c.oneStart.Do(func() {
		go c.loop()
		// Initiating initial connection to NATS server if failed, application fails
		// otherwise loop is taking over the session life cycle management.
		cleanUpAfterFailure := func(err error) {
			c.cancel()
			c.startupErr = err
			if nc != nil {
				nc.Close()
				nc = nil
			}
		}
		nc, err = c.options.Connect()
		if err != nil {
			cleanUpAfterFailure(fmt.Errorf("failed to connect to NATS: %w", err))
			return
		}
		if nc == nil {
			cleanUpAfterFailure(fmt.Errorf("failed to initialize NATS connection"))
			return
		}
		if c.ctx.Err() != nil {
			cleanUpAfterFailure(fmt.Errorf("context canceled before starting: %w", c.ctx.Err()))
			return
		}
		js, err := jetstream.New(nc)
		if err != nil {
			cleanUpAfterFailure(fmt.Errorf("failed to create JetStream context: %w", err))
			return
		}
		consumers, err := c.connectToConsumers(js)
		if err != nil {
			c.consumerStats.natsConsumerConnectFailures.Add(1)
			cleanUpAfterFailure(fmt.Errorf("failed to connect to consumer: %w", err))
			return
		}
		c.consumers = consumers
		for _, t := range c.topics {
			c.wg.Add(1)
			go func(topic string, cons jetstream.Consumer, batchCh chan []Message) {
				defer c.wg.Done()
				c.topicProcessor(topic, cons, batchCh)
			}(t.Name, consumers[t.Name], t.BatchChannel)
		}
		c.nc = nc
		c.js = js
	})

	return c.startupErr
}

func (c *consumer) Stop() {
	c.mux.Lock()
	if !c.startCalled {
		c.mux.Unlock()
		return
	}
	sendStop := !c.stopRequested
	c.stopRequested = true
	c.mux.Unlock()

	if sendStop {
		close(c.drainCh)
		select {
		case c.connectionState <- stopping:
		case <-c.done:
		}
	}
	<-c.done
}

func compareFilterSubjects(f1, f2 []string) bool {
	if len(f1) != len(f2) {
		return false
	}
	slices.Sort(f1)
	slices.Sort(f2)
	for i := range f1 {
		if f1[i] != f2[i] {
			return false
		}
	}
	return true
}

func compareConsumerCfg(c1, c2 jetstream.ConsumerConfig) (bool, bool) {
	cfgCompatoble := c1.AckPolicy == c2.AckPolicy &&
		c1.DeliverPolicy == c2.DeliverPolicy
	if !cfgCompatoble {
		return false, false
	}
	filtersEq := compareFilterSubjects(slices.Clone(c1.FilterSubjects), slices.Clone(c2.FilterSubjects))
	return c1.Durable == c2.Durable &&
		c1.AckWait == c2.AckWait &&
		c1.MaxAckPending == c2.MaxAckPending &&
		c1.MaxDeliver == c2.MaxDeliver &&
		filtersEq &&
		c1.FilterSubject == c2.FilterSubject, cfgCompatoble
}

func durableFor(durable, filter string) string {
	s := sha256.Sum256([]byte(filter))
	return fmt.Sprintf("%s-%s", durable, hex.EncodeToString(s[:])[:12])
}

func (c *consumer) connectToConsumers(js jetstream.JetStream) (map[string]jetstream.Consumer, error) {
	consumers := make(map[string]jetstream.Consumer)
	filters := c.GetTopicNames()
	slices.Sort(filters)
	for _, filter := range filters {
		cfg := jetstream.ConsumerConfig{
			Durable:       durableFor(c.durable, filter),
			AckPolicy:     jetstream.AckExplicitPolicy,
			DeliverPolicy: jetstream.DeliverAllPolicy,
			AckWait:       c.ackWait,
			MaxAckPending: c.maxAckPending,
			MaxDeliver:    c.maxDeliver,
		}
		consumerFilterCfg(&cfg, []string{filter})
		consumer, err := js.Consumer(c.ctx, c.stream, durableFor(c.durable, filter))
		if err == nil {
			// Need to check subscriptions and update if not matching the desired configuration
			glog.Infof("Consumer already exists for stream %s and durable %s (created at %v)", consumer.CachedInfo().Stream, consumer.CachedInfo().Name, consumer.CachedInfo().Created)
			info, err := consumer.Info(c.ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to get consumer info for stream %s and durable %s (filter: %q): %w", consumer.CachedInfo().Stream, consumer.CachedInfo().Name, filter, err)
			}
			if eq, compat := compareConsumerCfg(cfg, info.Config); !compat {
				return nil, fmt.Errorf("consumer configuration for stream %s and durable %s (filter: %q) is not compatible, AckPolicy or DeliverPolicy mismatch", consumer.CachedInfo().Stream, consumer.CachedInfo().Name, filter)
			} else if !eq {
				consumer, err = js.UpdateConsumer(c.ctx, c.stream, cfg)
				if err != nil {
					return nil, fmt.Errorf("failed to update consumer for stream %s and durable %s (filter: %q): %w", c.stream, cfg.Durable, filter, err)
				}
				c.consumerStats.natsConsumerUpdatedTotal.Add(1)
				glog.Infof("Consumer configuration for stream %s and durable %s has been updated", consumer.CachedInfo().Stream, consumer.CachedInfo().Name)
			} else {
				glog.Infof("Consumer configuration for stream %s and durable %s is up-to-date", consumer.CachedInfo().Stream, consumer.CachedInfo().Name)
			}
		} else if errors.Is(err, jetstream.ErrConsumerNotFound) {
			// Need to create the consumer if it does not exist
			glog.Infof("Consumer does not exist for stream %s and durable %s (filter %q) creating it", c.stream, c.durable, filter)
			consumer, err = js.CreateConsumer(c.ctx, c.stream,
				cfg,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to create consumer for stream %s and durable %s (filter: %q): %w", c.stream, durableFor(c.durable, filter), filter, err)
			}
			c.consumerStats.natsConsumerCreatedTotal.Add(1)
		} else {
			return nil, fmt.Errorf("failed to get consumer for stream %s and durable %s (filter: %q): %w", c.stream, durableFor(c.durable, filter), filter, err)
		}
		consumers[filter] = consumer
	}

	return consumers, nil
}

func (c *consumer) connectToConsumer(js jetstream.JetStream) (jetstream.Consumer, error) {
	cfg := jetstream.ConsumerConfig{
		Durable:       c.durable,
		AckPolicy:     jetstream.AckExplicitPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		AckWait:       c.ackWait,
		MaxAckPending: c.maxAckPending,
		MaxDeliver:    c.maxDeliver,
	}
	filters := c.GetTopicNames()
	slices.Sort(filters)
	consumerFilterCfg(&cfg, filters)
	consumer, err := js.Consumer(c.ctx, c.stream, c.durable)
	if err == nil {
		// Need to check subscriptions and update if not matching the desired configuration
		glog.Infof("Consumer already exists for stream %s and durable %s (created at %v)", consumer.CachedInfo().Stream, consumer.CachedInfo().Name, consumer.CachedInfo().Created)
		info, err := consumer.Info(c.ctx)
		if err != nil {
			return nil, err
		}
		if eq, compat := compareConsumerCfg(cfg, info.Config); !compat {
			return nil, fmt.Errorf("consumer configuration for stream %s and durable %s (filter: %q) is not compatible, AckPolicy or DeliverPolicy mismatch", consumer.CachedInfo().Stream, consumer.CachedInfo().Name, c.GetTopicNames())
		} else if !eq {
			consumerFilterCfg(&cfg, c.GetTopicNames())
			consumer, err = js.UpdateConsumer(c.ctx, c.stream, cfg)
			if err != nil {
				return nil, fmt.Errorf("failed to update consumer for stream %s and durable %s (filters: %q): %w", c.stream, cfg.Durable, c.GetTopicNames(), err)
			}
			glog.Infof("Consumer configuration for stream %s and durable %s has been updated", consumer.CachedInfo().Stream, consumer.CachedInfo().Name)
		} else {
			glog.Infof("Consumer configuration for stream %s and durable %s is up-to-date", consumer.CachedInfo().Stream, consumer.CachedInfo().Name)
		}
	} else if errors.Is(err, jetstream.ErrConsumerNotFound) {
		// Need to create the consumer if it does not exist
		consumer, err = js.CreateConsumer(c.ctx, c.stream, cfg)
		if err != nil {
			return nil, err
		}
	} else {
		return nil, err
	}

	return consumer, nil
}

func (c *consumer) GetTopics() []TopicDescr {
	return c.topics
}

func (c *consumer) GetTopicNames() []string {
	topics := make([]string, len(c.topics))
	for i, t := range c.topics {
		topics[i] = t.Name
	}
	return topics
}

type ackBatch struct {
	topic    string
	msgs     []Message
	deadline time.Time // fetch time + ~80% of ackWait
}

func (c *consumer) ackLoop(ledger <-chan ackBatch, ackDone chan<- struct{}) {
	for {
		select {
		case b, ok := <-ledger:
			if !ok {
				close(ackDone)
				return // fetch loop closed the ledger: nothing more to wait for
			}
			c.resolveBatch(b)
		case <-c.ctx.Done():
			close(ackDone)
			return
		}
	}
}

func (c *consumer) resolveBatch(b ackBatch) {
	// One absolute deadline for the whole batch.
	ctx, cancel := context.WithDeadline(c.ctx, b.deadline)
	defer cancel()
	for _, m := range b.msgs {
		err, ok := waitResult(ctx, m.AckCh)
		switch {
		case !ok:
			// Also reached when the consumer is shutting down, either way the
			// message stays unacknowledged and the server redelivers it.
			c.count(b.topic, ctrMessagesAckTimeout)
			glog.Warningf("no ack result before deadline for topic %s, leaving redelivery to the server", b.topic)
		case err == nil:
			c.count(b.topic, ctrMessagesProcessed)
			if aerr := m.Msg.Ack(); aerr != nil {
				c.count(b.topic, ctrMessageAckErrors)
				glog.Warningf("failed to ack a message for topic %s: %v", b.topic, aerr)
			}
		default:
			c.count(b.topic, ctrMessagesFailed)
			if nerr := m.Msg.NakWithDelay(time.Second); nerr != nil { // see backoff note below
				c.count(b.topic, ctrMessageNakErrors)
				glog.Warningf("failed to nak a message for topic %s: %v", b.topic, nerr)
			}
		}
	}
}

// waitResult prefers an already-buffered result over a fired deadline, so
// a message that finished in time is never reported as timed out.
func waitResult(ctx context.Context, ch <-chan error) (error, bool) {
	select {
	case err := <-ch:
		return err, true
	default:
	}
	select {
	case err := <-ch:
		return err, true
	case <-ctx.Done():
		return nil, false
	}
}

// ackMsg acknowledges a message and counts a failure to do so.
func (c *consumer) ackMsg(topic string, m jetstream.Msg) {
	if err := m.Ack(); err != nil {
		c.count(topic, ctrMessageAckErrors)
		glog.Warningf("failed to ack a message for topic %s: %v", topic, err)
	}
}

func (c *consumer) topicProcessor(topic string, consumer jetstream.Consumer, batchCh chan []Message) {
	fetchBatchSize := max(1, min(c.maxAckPending/4, 128))
	// failures counts consecutive failed fetches and drives the backoff.
	failures := 0
	ledger := make(chan ackBatch, 10)
	ackDone := make(chan struct{})
	if c.reliableDelivery {
		// Reliable delivery: every delivered message is resolved by the ack loop.
		go c.ackLoop(ledger, ackDone)
	} else {
		close(ackDone) // no ack loop to wait for
	}

	// Whatever the reason to stop, tell the downstream reader that no more
	// batches are coming, then let the ack loop resolve what is in flight.
	// The ack loop is bounded by the batch deadlines, so this cannot hang.
	defer func() {
		close(batchCh)
		close(ledger)
		select {
		case <-ackDone:
		case <-c.ctx.Done():
		}
	}()
	for c.ctx.Err() == nil {
		select {
		case <-c.drainCh:
			glog.Infof("Drain mode activated for topic %s", topic)
			return
		default:
		}
		// FetchContext cannot be combined with FetchMaxWait. Shutdown is checked
		// by the loop condition, a fetch returns within the 100ms wait anyway.
		msgs, err := consumer.Fetch(fetchBatchSize,
			jetstream.FetchMaxWait(100*time.Millisecond))
		if err != nil {
			if !c.handleFetchError(topic, err, &failures) {
				return
			}
			continue
		}
		batch := make([]Message, 0, fetchBatchSize)
		received := 0
		for m := range msgs.Messages() {
			if m == nil {
				c.count(topic, ctrMessageNil)
				continue
			}
			received++
			c.count(topic, ctrMessagesReceived)
			meta, err := m.Metadata()
			if err != nil {
				c.count(topic, ctrMessagesInvalid)
				// Delayed, an immediate nak would redeliver in a tight loop.
				m.NakWithDelay(time.Second)
				continue
			}
			updateMaxMessageAge(&c.consumerStats.natsMessageAgeMaxSeconds, meta.Timestamp, time.Now())
			if time.Since(meta.Timestamp) > c.maxMessageAge {
				// Expiry is a deliberate discard, acknowledge it so it is not
				// redelivered only to expire again.
				c.count(topic, ctrMessagesExpired)
				c.ackMsg(topic, m)
				continue
			}
			// AckCh is never nil, the application can always send its result.
			batch = append(batch, Message{
				Msg:   m,
				AckCh: make(chan error, 1),
			})
		}
		fetchErr := msgs.Error()

		// Messages received before a late error are still valid, deliver them.
		// Neither send may block a drain: undelivered messages are simply
		// redelivered by the server after AckWait.
		if len(batch) > 0 {
			if c.reliableDelivery {
				select {
				case ledger <- ackBatch{topic: topic, msgs: batch, deadline: time.Now().Add(c.ackWait * 8 / 10)}:
				case <-c.drainCh:
					c.countN(topic, ctrMessagesUndelivered, int64(len(batch)))
					return
				case <-c.ctx.Done():
					c.countN(topic, ctrMessagesUndelivered, int64(len(batch)))
					return
				}
			}
			select {
			case batchCh <- batch:
				c.countN(topic, ctrMessagesDelivered, int64(len(batch)))
				c.count(topic, ctrBatchesDelivered)
				if !c.reliableDelivery {
					// At most once: acknowledge only after the hand-over, so a
					// batch dropped on drain or shutdown is still redelivered.
					for _, m := range batch {
						c.ackMsg(topic, m.Msg)
					}
				}
			case <-c.drainCh:
				c.countN(topic, ctrMessagesUndelivered, int64(len(batch)))
				return
			case <-c.ctx.Done():
				c.countN(topic, ctrMessagesUndelivered, int64(len(batch)))
				return
			}
		}
		if fetchErr == nil {
			failures = 0
			// A fetch that returned nothing at all is a normal timeout.
			if received == 0 {
				c.count(topic, ctrFetchTimeouts)
			}
			continue
		}
		if !c.handleFetchError(topic, fetchErr, &failures) {
			return
		}
	}
}

// maxFetchFailures bounds consecutive recoverable fetch errors. With the
// backoff cap this is roughly a minute and a half before the topic gives up.
const maxFetchFailures = 20

type fetchAction uint8

const (
	fetchRetry fetchAction = iota
	fetchAbort
)

// classifyFetchError decides whether a fetch can succeed on a later attempt.
// Only errors known to be transient are retried. Anything unknown aborts, so
// it gets investigated instead of silently spinning.
func classifyFetchError(err error) fetchAction {
	switch {
	case errors.Is(err, jetstream.ErrNoHeartbeat),
		errors.Is(err, jetstream.ErrConsumerLeadershipChanged),
		errors.Is(err, jetstream.ErrServerShutdown),
		errors.Is(err, jetstream.ErrBatchCompleted),
		errors.Is(err, jetstream.ErrPinIDMismatch),
		errors.Is(err, nats.ErrNoResponders), // JetStream leader election or restart
		errors.Is(err, nats.ErrTimeout),
		errors.Is(err, nats.ErrDisconnected),
		errors.Is(err, nats.ErrReconnectBufExceeded):
		return fetchRetry
	}
	// Includes ErrConsumerDeleted, ErrBadRequest, ErrInvalidOption, a closed
	// or draining connection and the free-form "nats: <description>" errors.
	return fetchAbort
}

// handleFetchError reports whether the topic processor should keep going. On
// a recoverable error it sleeps for the backoff first.
func (c *consumer) handleFetchError(topic string, err error, failures *int) bool {
	if c.ctx.Err() != nil {
		return false // shutting down, not a failure
	}
	c.count(topic, ctrFetchErrors)
	if errors.Is(err, nats.ErrConnectionClosed) {
		c.count(topic, ctrFetchAborted)
		return false // the connection is gone for good, its closed callback is counted separately
	}
	if classifyFetchError(err) == fetchAbort {
		c.count(topic, ctrFetchAborted)
		glog.Errorf("Stopping topic %s, fetch failed with a non-recoverable error: %v", topic, err)
		return false
	}
	if *failures >= maxFetchFailures {
		c.count(topic, ctrFetchRetriesExhausted)
		glog.Errorf("Stopping topic %s, fetch kept failing for %d attempts, last error: %v", topic, *failures, err)
		return false
	}
	c.count(topic, ctrFetchRetries)
	glog.Warningf("Fetch for topic %s failed (attempt %d), retrying: %v", topic, *failures+1, err)
	if !sleepCtx(c.ctx, fetchBackoff(*failures)) {
		return false
	}
	*failures++
	return true
}

const (
	fetchBackoffMin = 250 * time.Millisecond
	fetchBackoffMax = 5 * time.Second
)

// fetchBackoff returns the delay before retrying after the given number of
// consecutive failures: exponential from fetchBackoffMin up to
// fetchBackoffMax, with jitter in the upper half of the interval.
func fetchBackoff(failures int) time.Duration {
	// The shift is capped so it cannot overflow; 250ms<<6 already exceeds the max.
	d := min(fetchBackoffMin<<min(max(failures, 0), 6), fetchBackoffMax)
	return d/2 + rand.N(d/2)
}

type natsConsumerOptions struct {
	maxMessageAge    time.Duration
	reliableDelivery bool
	tlsConfig        *tls.Config
}

func NewNATSConsumer(ctx context.Context, name string, cfg *NATSConsumerConfig) (NATSConsumer, error) {
	return NewNATSConsumerWithOpts(ctx, name, cfg)
}

func NewNATSConsumerWithOpts(ctx context.Context, name string, cfg *NATSConsumerConfig, opts ...NATSConsumerOption) (NATSConsumer, error) {
	// Implement the creation of a NATS consumer with options here
	options, err := applyNATSConsumerOptions(opts...)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, fmt.Errorf("NATSConsumerConfig cannot be nil")
	}
	if err := cfg.Validate(options); err != nil {
		return nil, err
	}
	nctx, cancel := context.WithCancel(ctx)
	// Start with the NATS client's defaults. In particular, AllowReconnect is
	// false in a zero-value nats.Options, so setting MaxReconnect alone would
	// still close the connection on its first disconnect.
	consumer := &consumer{
		ctx:             nctx,
		cancel:          cancel,
		connectionState: make(chan natsConnectionState, 1),
		done:            make(chan struct{}),
		drainCh:         make(chan struct{}),
		consumers:       make(map[string]jetstream.Consumer),
		topicStats:      make(map[string]*natsTopicStats),
	}
	natsOpts := nats.GetDefaultOptions()
	setupCallbacks(consumer, &natsOpts)
	natsOpts.Servers = slices.Clone(cfg.Servers)
	natsOpts.Name = name
	natsOpts.Timeout = natsTimeout
	natsOpts.MaxReconnect = maxReconnects
	natsOpts.ReconnectWait = waitReconnect
	if options.tlsConfig != nil {
		natsOpts.TLSConfig = options.tlsConfig
	}
	consumer.stream = cfg.Stream
	consumer.durable = cfg.Durable
	consumer.options = &natsOpts

	for _, topic := range cfg.Topics {
		consumer.topics = append(consumer.topics, TopicDescr{
			Name:         topic,
			BatchChannel: make(chan []Message, cfg.QueueCapacity),
		})
		consumer.topicStats[topic] = &natsTopicStats{}
	}
	consumer.ackWait = cfg.AckWait
	consumer.maxAckPending = cfg.MaxAckPending
	consumer.maxDeliver = cfg.MaxDeliver
	consumer.maxMessageAge = cfg.MaxMessageAge
	consumer.reliableDelivery = options.reliableDelivery || cfg.ReliableDelivery

	return consumer, nil
}

func consumerFilterCfg(cfg *jetstream.ConsumerConfig, topics []string) *jetstream.ConsumerConfig {
	if cfg == nil {
		return nil
	}
	switch len(topics) {
	case 0:
		// No topics to filter
	case 1:
		cfg.FilterSubject = topics[0]
		cfg.FilterSubjects = nil
	default:
		// Handle multiple topics if needed
		cfg.FilterSubjects = topics
		cfg.FilterSubject = ""
	}

	return cfg
}

// sleepCtx waits for d or until ctx is done. It reports whether the full
// duration elapsed, so callers can stop when it returns false.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func waitTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	c := make(chan struct{})
	go func() {
		defer close(c)
		wg.Wait()
	}()
	select {
	case <-c:
		return true
	case <-time.After(timeout):
		return false
	}
}
