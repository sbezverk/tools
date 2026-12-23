package nats_consumer

import (
	"fmt"
	"net/url"
	"strings"
)

func (cfg *NATSConsumerConfig) Validate(options *natsConsumerOptions) error {
	if len(cfg.Servers) == 0 {
		return fmt.Errorf("at least one NATS server URL must be specified")
	}
	for i, server := range cfg.Servers {
		server = strings.TrimSpace(server)
		if server == "" {
			return fmt.Errorf("NATS server URL at index %d is empty", i)
		}
		url, err := url.Parse(server)
		if err != nil {
			return fmt.Errorf("invalid NATS server URL at index %d: %v", i, err)
		}
		if options != nil && options.tlsConfig != nil {
			if url.Scheme != "tls" {
				return fmt.Errorf("TLS config provided but NATS server URL at index %d is not secure", i)
			}
		} else if url.Scheme == "tls" {
			return fmt.Errorf("NATS server URL at index %d is secure but no TLS config provided", i)
		} else if url.Scheme != "nats" {
			return fmt.Errorf("NATS server URL at index %d has unsupported scheme: %s", i, url.Scheme)
		}
		cfg.Servers[i] = server
	}
	durable := strings.TrimSpace(cfg.Durable)
	if durable == "" {
		return fmt.Errorf("durable name must be specified")
	}
	cfg.Durable = durable

	if cfg.MaxMessageAge < 0 || cfg.MaxMessageAge > MaxMessageAgeLimit {
		return fmt.Errorf("max message age must be positive or 0 for the default value and not exceed %d", MaxMessageAgeLimit)
	}
	if cfg.MaxMessageAge == 0 {
		cfg.MaxMessageAge = DefaultMaxMessageAge
	}

	stream := strings.TrimSpace(cfg.Stream)
	if stream == "" {
		return fmt.Errorf("stream name must be specified")
	}
	cfg.Stream = stream

	topics, err := validateTopics(cfg.Topics)
	if err != nil {
		return err
	}
	cfg.Topics = topics

	if cfg.QueueCapacity < 0 || cfg.QueueCapacity > MaxQueueCapacity {
		return fmt.Errorf("queue capacity must be positive or 0 for the default value and not exceed %d", MaxQueueCapacity)
	}
	if cfg.QueueCapacity == 0 {
		cfg.QueueCapacity = DefaultQueueCapacity
	}
	if cfg.MaxAckPending < 0 || cfg.MaxAckPending > MaxAckPending {
		return fmt.Errorf("max ack pending must be positive or 0 for the default value and not exceed %d", MaxAckPending)
	}
	if cfg.MaxAckPending == 0 {
		cfg.MaxAckPending = DefaultAckPending
	}
	if cfg.AckWait < 0 || cfg.AckWait > MaxAckWait {
		return fmt.Errorf("ack wait must be positive or 0 for the default value and not exceed %d", MaxAckWait)
	}
	if cfg.AckWait == 0 {
		cfg.AckWait = DefaultAckWait
	}
	if cfg.MaxDeliver < 0 || cfg.MaxDeliver > MaxDeliverAttempts {
		return fmt.Errorf("max deliver must be positive or 0 for the default value and not exceed %d", MaxDeliverAttempts)
	}
	if cfg.MaxDeliver == 0 {
		cfg.MaxDeliver = DefaultDeliverAttempts
	}

	return nil
}

// validateTopics validates NATS subject filters and returns the normalized list.
//
// Rules:
//   - at least one filter is required;
//   - surrounding whitespace is trimmed; empty filters are rejected;
//   - a filter is dot-separated tokens, no empty tokens, no inner whitespace;
//   - "*" matches exactly one token and must be a whole token;
//   - ">" matches one or more tokens and must be the whole last token;
//   - exact duplicates (after trimming) are silently collapsed, order preserved;
//   - distinct filters that overlap (e.g. "a.*" and "a.b") are rejected, since
//     JetStream does not allow overlapping filter subjects in one consumer.
func validateTopics(topics []string) ([]string, error) {
	if len(topics) == 0 {
		return nil, fmt.Errorf("at least one topic must be specified")
	}
	result := make([]string, 0, len(topics))
	seen := make(map[string]struct{}, len(topics))
	for i, t := range topics {
		t = strings.TrimSpace(t)
		if t == "" {
			return nil, fmt.Errorf("topic at index %d is empty", i)
		}
		if err := validateSubjectFilter(t); err != nil {
			return nil, fmt.Errorf("invalid topic %q at index %d: %w", t, i, err)
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		result = append(result, t)
	}
	for i := 0; i < len(result); i++ {
		for j := i + 1; j < len(result); j++ {
			if subjectFiltersOverlap(result[i], result[j]) {
				return nil, fmt.Errorf("topics %q and %q overlap", result[i], result[j])
			}
		}
	}
	return result, nil
}

func validateSubjectFilter(s string) error {
	if strings.ContainsAny(s, " \t\r\n") {
		return fmt.Errorf("must not contain whitespace")
	}
	tokens := strings.Split(s, ".")
	for i, tok := range tokens {
		switch {
		case tok == "":
			return fmt.Errorf("must not contain empty tokens")
		case tok == ">":
			if i != len(tokens)-1 {
				return fmt.Errorf("'>' wildcard is allowed only as the last token")
			}
		case tok == "*":
		case strings.ContainsAny(tok, "*>"):
			return fmt.Errorf("wildcards must be a whole token")
		}
	}
	return nil
}

// subjectFiltersOverlap reports whether some subject can match both filters.
// Both filters must already be valid.
func subjectFiltersOverlap(a, b string) bool {
	at, bt := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(at) && i < len(bt); i++ {
		if at[i] == ">" || bt[i] == ">" {
			return true
		}
		if at[i] != "*" && bt[i] != "*" && at[i] != bt[i] {
			return false
		}
	}
	return len(at) == len(bt)
}
