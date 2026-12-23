package nats_consumer

import (
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/sbezverk/tools/stats_server"
)

var _ stats_server.StatsProvider = &consumer{}

type counter int

// Counters shared by the per topic and the consumer level statistics. Together
// they should tell what happened to every message and every fetch, without
// having to read the logs.
const (
	ctrMessageNil            counter = iota // nil message returned by a fetch
	ctrMessagesReceived                     // every message returned by a fetch
	ctrMessagesExpired                      // older than the max message age, nak'ed
	ctrMessagesInvalid                      // metadata unavailable, nak'ed
	ctrMessagesDelivered                    // handed to the topic's BatchChannel
	ctrMessagesUndelivered                  // fetched but not handed over (drain or shutdown), server redelivers
	ctrMessagesProcessed                    // application reported success, ack requested
	ctrMessagesFailed                       // application reported an error, nak requested
	ctrMessagesAckTimeout                   // no application result before the ack deadline (or shutdown), server redelivers
	ctrMessageAckErrors                     // publishing an ack failed
	ctrMessageNakErrors                     // publishing a nak failed
	ctrBatchesDelivered                     // non-empty batches handed to the BatchChannel
	ctrFetchTimeouts                        // fetch ended without messages, normal when idle
	ctrFetchErrors                          // every fetch error, recoverable or not
	ctrFetchRetries                         // recoverable fetch errors that were retried
	ctrFetchAborted                         // non-recoverable fetch error, the topic stopped
	ctrFetchRetriesExhausted                // too many consecutive recoverable errors, the topic stopped
	numCounters
)

type natsCounters struct {
	v [numCounters]atomic.Int64
}

type natsTopicStats struct {
	natsCounters
}

type natsConsumerStats struct {
	natsCounters
	natsMessageAgeMaxSeconds atomic.Int64

	// Connection and lifecycle events, only meaningful for the whole consumer.
	natsConnectedTotal          atomic.Int64
	natsDisconnectedTotal       atomic.Int64
	natsReconnectedTotal        atomic.Int64
	natsReconnectErrorsTotal    atomic.Int64
	natsClosedTotal             atomic.Int64
	natsSlowConsumerTotal       atomic.Int64
	natsPermissionViolations    atomic.Int64
	natsAsyncErrorsTotal        atomic.Int64
	natsLameDuckTotal           atomic.Int64
	natsConsumerCreatedTotal    atomic.Int64
	natsConsumerUpdatedTotal    atomic.Int64
	natsDrainTimeoutsTotal      atomic.Int64
	natsStopTimeoutsTotal       atomic.Int64
	natsConsumerConnectFailures atomic.Int64
}

// NATSCounters is the set of counters reported per topic and for the consumer.
type NATSCounters struct {
	NATSMessageNilTotal            int64 `json:"nats_message_nil_total"`
	NATSMessagesReceivedTotal      int64 `json:"nats_messages_received_total"`
	NATSMessagesExpiredTotal       int64 `json:"nats_messages_expired_total"`
	NATSMessagesInvalidTotal       int64 `json:"nats_messages_invalid_total"`
	NATSMessagesDeliveredTotal     int64 `json:"nats_messages_delivered_total"`
	NATSMessagesUndeliveredTotal   int64 `json:"nats_messages_undelivered_total"`
	NATSMessagesProcessedTotal     int64 `json:"nats_messages_processed_total"`
	NATSMessagesFailedTotal        int64 `json:"nats_messages_failed_total"`
	NATSMessagesAckTimeoutTotal    int64 `json:"nats_messages_ack_timeout_total"`
	NATSMessageAckErrorsTotal      int64 `json:"nats_message_ack_errors_total"`
	NATSMessageNakErrorsTotal      int64 `json:"nats_message_nak_errors_total"`
	NATSBatchesDeliveredTotal      int64 `json:"nats_batches_delivered_total"`
	NATSFetchTimeoutsTotal         int64 `json:"nats_fetch_timeouts_total"`
	NATSFetchErrorsTotal           int64 `json:"nats_fetch_errors_total"`
	NATSFetchRetriesTotal          int64 `json:"nats_fetch_retries_total"`
	NATSFetchAbortedTotal          int64 `json:"nats_fetch_aborted_total"`
	NATSFetchRetriesExhaustedTotal int64 `json:"nats_fetch_retries_exhausted_total"`
}

type NATSTopicStats struct {
	NATSCounters
}

type NATSConsumerStats struct {
	NATSCounters
	NATSMessageAgeMaxSeconds    int64 `json:"nats_message_age_max_seconds"`
	NATSConnectedTotal          int64 `json:"nats_connected_total"`
	NATSDisconnectedTotal       int64 `json:"nats_disconnected_total"`
	NATSReconnectedTotal        int64 `json:"nats_reconnected_total"`
	NATSReconnectErrorsTotal    int64 `json:"nats_reconnect_errors_total"`
	NATSClosedTotal             int64 `json:"nats_closed_total"`
	NATSSlowConsumerTotal       int64 `json:"nats_slow_consumer_total"`
	NATSPermissionViolations    int64 `json:"nats_permission_violations_total"`
	NATSAsyncErrorsTotal        int64 `json:"nats_async_errors_total"`
	NATSLameDuckTotal           int64 `json:"nats_lame_duck_total"`
	NATSConsumerCreatedTotal    int64 `json:"nats_consumer_created_total"`
	NATSConsumerUpdatedTotal    int64 `json:"nats_consumer_updated_total"`
	NATSDrainTimeoutsTotal      int64 `json:"nats_drain_timeouts_total"`
	NATSStopTimeoutsTotal       int64 `json:"nats_stop_timeouts_total"`
	NATSConsumerConnectFailures int64 `json:"nats_consumer_connect_failures_total"`
}

func (n *natsCounters) snapshot() NATSCounters {
	return NATSCounters{
		NATSMessageNilTotal:            n.v[ctrMessageNil].Load(),
		NATSMessagesReceivedTotal:      n.v[ctrMessagesReceived].Load(),
		NATSMessagesExpiredTotal:       n.v[ctrMessagesExpired].Load(),
		NATSMessagesInvalidTotal:       n.v[ctrMessagesInvalid].Load(),
		NATSMessagesDeliveredTotal:     n.v[ctrMessagesDelivered].Load(),
		NATSMessagesUndeliveredTotal:   n.v[ctrMessagesUndelivered].Load(),
		NATSMessagesProcessedTotal:     n.v[ctrMessagesProcessed].Load(),
		NATSMessagesFailedTotal:        n.v[ctrMessagesFailed].Load(),
		NATSMessagesAckTimeoutTotal:    n.v[ctrMessagesAckTimeout].Load(),
		NATSMessageAckErrorsTotal:      n.v[ctrMessageAckErrors].Load(),
		NATSMessageNakErrorsTotal:      n.v[ctrMessageNakErrors].Load(),
		NATSBatchesDeliveredTotal:      n.v[ctrBatchesDelivered].Load(),
		NATSFetchTimeoutsTotal:         n.v[ctrFetchTimeouts].Load(),
		NATSFetchErrorsTotal:           n.v[ctrFetchErrors].Load(),
		NATSFetchRetriesTotal:          n.v[ctrFetchRetries].Load(),
		NATSFetchAbortedTotal:          n.v[ctrFetchAborted].Load(),
		NATSFetchRetriesExhaustedTotal: n.v[ctrFetchRetriesExhausted].Load(),
	}
}

// count increments a counter for the topic and for the whole consumer.
func (c *consumer) count(topic string, ctr counter) {
	c.countN(topic, ctr, 1)
}

func (c *consumer) countN(topic string, ctr counter, n int64) {
	if n == 0 {
		return
	}
	c.consumerStats.v[ctr].Add(n)
	// topicStats is filled once at construction and read only afterwards.
	if ts, ok := c.topicStats[topic]; ok {
		ts.v[ctr].Add(n)
	}
}

// updateMaxMessageAge records the oldest message age seen, in seconds.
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

func (c *consumer) GetTopicStats(topic string) (*NATSTopicStats, bool) {
	if stats, ok := c.topicStats[topic]; ok {
		return &NATSTopicStats{NATSCounters: stats.snapshot()}, true
	}
	return nil, false
}

func (c *consumer) GetConsumerStats() *NATSConsumerStats {
	s := &c.consumerStats
	return &NATSConsumerStats{
		NATSCounters:                s.snapshot(),
		NATSMessageAgeMaxSeconds:    s.natsMessageAgeMaxSeconds.Load(),
		NATSConnectedTotal:          s.natsConnectedTotal.Load(),
		NATSDisconnectedTotal:       s.natsDisconnectedTotal.Load(),
		NATSReconnectedTotal:        s.natsReconnectedTotal.Load(),
		NATSReconnectErrorsTotal:    s.natsReconnectErrorsTotal.Load(),
		NATSClosedTotal:             s.natsClosedTotal.Load(),
		NATSSlowConsumerTotal:       s.natsSlowConsumerTotal.Load(),
		NATSPermissionViolations:    s.natsPermissionViolations.Load(),
		NATSAsyncErrorsTotal:        s.natsAsyncErrorsTotal.Load(),
		NATSLameDuckTotal:           s.natsLameDuckTotal.Load(),
		NATSConsumerCreatedTotal:    s.natsConsumerCreatedTotal.Load(),
		NATSConsumerUpdatedTotal:    s.natsConsumerUpdatedTotal.Load(),
		NATSDrainTimeoutsTotal:      s.natsDrainTimeoutsTotal.Load(),
		NATSStopTimeoutsTotal:       s.natsStopTimeoutsTotal.Load(),
		NATSConsumerConnectFailures: s.natsConsumerConnectFailures.Load(),
	}
}

func (c *consumer) GetStatsJson() ([]byte, error) {
	stats := struct {
		ConsumerStats *NATSConsumerStats
		TopicStats    map[string]*NATSTopicStats
	}{
		ConsumerStats: c.GetConsumerStats(),
		TopicStats:    make(map[string]*NATSTopicStats),
	}
	for topic := range c.topicStats {
		if ts, ok := c.GetTopicStats(topic); ok {
			stats.TopicStats[topic] = ts
		}
	}
	return json.Marshal(stats)
}
