package nats_consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func TestValidateTopics(t *testing.T) {
	tests := []struct {
		name    string
		topics  []string
		want    []string
		wantErr bool
	}{
		{name: "nil", topics: nil, wantErr: true},
		{name: "empty slice", topics: []string{}, wantErr: true},
		{name: "empty string", topics: []string{""}, wantErr: true},
		{name: "blank string", topics: []string{"   "}, wantErr: true},
		{name: "empty token", topics: []string{"a..b"}, wantErr: true},
		{name: "leading dot", topics: []string{".a"}, wantErr: true},
		{name: "trailing dot", topics: []string{"a."}, wantErr: true},
		{name: "inner whitespace", topics: []string{"a b"}, wantErr: true},
		{name: "partial star", topics: []string{"a*"}, wantErr: true},
		{name: "partial gt", topics: []string{"a>"}, wantErr: true},
		{name: "gt not last", topics: []string{"a.>.b"}, wantErr: true},
		{name: "one invalid among valid", topics: []string{"a.b", ""}, wantErr: true},
		{name: "star overlaps literal", topics: []string{"a.*", "a.b"}, wantErr: true},
		{name: "gt overlaps deeper literal", topics: []string{"a.>", "a.b.c"}, wantErr: true},
		{name: "star overlaps star", topics: []string{"a.*.c", "a.b.*"}, wantErr: true},
		{name: "single literal", topics: []string{"gobmp.parsed.ls_node"}, want: []string{"gobmp.parsed.ls_node"}},
		{
			name:   "multiple literals",
			topics: []string{"gobmp.parsed.ls_node", "gobmp.parsed.ls_srv6_sid"},
			want:   []string{"gobmp.parsed.ls_node", "gobmp.parsed.ls_srv6_sid"},
		},
		{name: "star wildcard", topics: []string{"gobmp.parsed.*"}, want: []string{"gobmp.parsed.*"}},
		{name: "gt wildcard", topics: []string{"gobmp.>"}, want: []string{"gobmp.>"}},
		{name: "bare gt", topics: []string{">"}, want: []string{">"}},
		{name: "trimmed", topics: []string{"  a.b  "}, want: []string{"a.b"}},
		{name: "duplicates collapsed", topics: []string{"a.b", "c.d", " a.b"}, want: []string{"a.b", "c.d"}},
		{name: "different depth no overlap", topics: []string{"a.*", "a.b.c"}, want: []string{"a.*", "a.b.c"}},
		{name: "different literals no overlap", topics: []string{"a.*.c", "a.*.d"}, want: []string{"a.*.c", "a.*.d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateTopics(tt.topics)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTopics(%q) error = %v, wantErr %v", tt.topics, err, tt.wantErr)
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("validateTopics(%q) = %q, want %q", tt.topics, got, tt.want)
			}
		})
	}
}

func TestCompareFilterSubjects(t *testing.T) {
	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{name: "both nil", want: true},
		{name: "nil and empty", a: nil, b: []string{}, want: true},
		{name: "same order", a: []string{"a", "b"}, b: []string{"a", "b"}, want: true},
		{name: "different order", a: []string{"c", "a", "b"}, b: []string{"b", "c", "a"}, want: true},
		{name: "different length", a: []string{"a"}, b: []string{"a", "b"}, want: false},
		{name: "different element", a: []string{"a", "b"}, b: []string{"a", "c"}, want: false},
		{name: "duplicates are counted", a: []string{"a", "a", "b"}, b: []string{"a", "b", "b"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := compareFilterSubjects(tt.a, tt.b); got != tt.want {
				t.Errorf("compareFilterSubjects(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func baseConsumerCfg() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:        "dur",
		AckPolicy:      jetstream.AckExplicitPolicy,
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		AckWait:        10 * time.Second,
		MaxAckPending:  512,
		MaxDeliver:     5,
		FilterSubjects: []string{"a.b", "c.d"},
	}
}

func TestCompareConsumerCfg(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*jetstream.ConsumerConfig)
		wantEqual  bool
		wantCompat bool
	}{
		{name: "identical", mutate: func(*jetstream.ConsumerConfig) {}, wantEqual: true, wantCompat: true},
		{
			name:       "filters in different order",
			mutate:     func(c *jetstream.ConsumerConfig) { c.FilterSubjects = []string{"c.d", "a.b"} },
			wantEqual:  true,
			wantCompat: true,
		},
		{
			name:       "different filters",
			mutate:     func(c *jetstream.ConsumerConfig) { c.FilterSubjects = []string{"a.b", "x.y"} },
			wantCompat: true,
		},
		{
			name:       "different single filter",
			mutate:     func(c *jetstream.ConsumerConfig) { c.FilterSubjects = nil; c.FilterSubject = "a.b" },
			wantCompat: true,
		},
		{
			name:       "different ack wait",
			mutate:     func(c *jetstream.ConsumerConfig) { c.AckWait = time.Second },
			wantCompat: true,
		},
		{
			name:       "different max ack pending",
			mutate:     func(c *jetstream.ConsumerConfig) { c.MaxAckPending = 1 },
			wantCompat: true,
		},
		{
			name:       "different max deliver",
			mutate:     func(c *jetstream.ConsumerConfig) { c.MaxDeliver = 1 },
			wantCompat: true,
		},
		{
			name:       "different durable",
			mutate:     func(c *jetstream.ConsumerConfig) { c.Durable = "other" },
			wantCompat: true,
		},
		{
			name:   "different ack policy",
			mutate: func(c *jetstream.ConsumerConfig) { c.AckPolicy = jetstream.AckNonePolicy },
		},
		{
			name:   "different deliver policy",
			mutate: func(c *jetstream.ConsumerConfig) { c.DeliverPolicy = jetstream.DeliverNewPolicy },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c1, c2 := baseConsumerCfg(), baseConsumerCfg()
			tt.mutate(&c2)
			eq, compat := compareConsumerCfg(c1, c2)
			if eq != tt.wantEqual || compat != tt.wantCompat {
				t.Errorf("compareConsumerCfg() = (%v, %v), want (%v, %v)", eq, compat, tt.wantEqual, tt.wantCompat)
			}
		})
	}
}

func TestCompareConsumerCfgDoesNotReorderInput(t *testing.T) {
	c1, c2 := baseConsumerCfg(), baseConsumerCfg()
	c1.FilterSubjects = []string{"c.d", "a.b"}
	compareConsumerCfg(c1, c2)
	if want := []string{"c.d", "a.b"}; !reflect.DeepEqual(c1.FilterSubjects, want) {
		t.Errorf("FilterSubjects = %q, want %q", c1.FilterSubjects, want)
	}
}

func TestConsumerFilterCfg(t *testing.T) {
	tests := []struct {
		name         string
		cfg          jetstream.ConsumerConfig
		topics       []string
		wantSubject  string
		wantSubjects []string
	}{
		{name: "no topics leaves filters empty", cfg: jetstream.ConsumerConfig{}},
		{name: "single topic", topics: []string{"a.b"}, wantSubject: "a.b"},
		{name: "multiple topics", topics: []string{"a.b", "c.d"}, wantSubjects: []string{"a.b", "c.d"}},
		{
			name:        "single topic clears stale filter subjects",
			cfg:         jetstream.ConsumerConfig{FilterSubjects: []string{"x", "y"}},
			topics:      []string{"a.b"},
			wantSubject: "a.b",
		},
		{
			name:         "multiple topics clear stale filter subject",
			cfg:          jetstream.ConsumerConfig{FilterSubject: "x"},
			topics:       []string{"a.b", "c.d"},
			wantSubjects: []string{"a.b", "c.d"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			got := consumerFilterCfg(&cfg, tt.topics)
			if got != &cfg {
				t.Fatalf("consumerFilterCfg() did not return its argument")
			}
			if cfg.FilterSubject != tt.wantSubject {
				t.Errorf("FilterSubject = %q, want %q", cfg.FilterSubject, tt.wantSubject)
			}
			if !reflect.DeepEqual(cfg.FilterSubjects, tt.wantSubjects) {
				t.Errorf("FilterSubjects = %q, want %q", cfg.FilterSubjects, tt.wantSubjects)
			}
		})
	}
	if consumerFilterCfg(nil, []string{"a"}) != nil {
		t.Error("consumerFilterCfg(nil) should return nil")
	}
}

func TestNewNATSConsumerWithOptsConfig(t *testing.T) {
	cfg := &NATSConsumerConfig{
		Servers:       []string{"nats://127.0.0.1:4222"},
		Stream:        "stream",
		Durable:       "dur",
		Topics:        []string{"a.b", "c.d"},
		QueueCapacity: 7,
		MaxAckPending: 11,
		AckWait:       3 * time.Second,
		MaxDeliver:    4,
	}
	nc, err := NewNATSConsumerWithOpts(context.Background(), "test", cfg)
	if err != nil {
		t.Fatalf("NewNATSConsumerWithOpts() error = %v", err)
	}
	c := nc.(*consumer)
	defer c.cancel()

	if got, want := c.GetTopicNames(), []string{"a.b", "c.d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("GetTopicNames() = %q, want %q", got, want)
	}
	topics := c.GetTopics()
	if len(topics) != 2 {
		t.Fatalf("GetTopics() returned %d topics, want 2", len(topics))
	}
	for _, td := range topics {
		if td.BatchChannel == nil || cap(td.BatchChannel) != 7 {
			t.Errorf("topic %q batch channel capacity = %d, want 7", td.Name, cap(td.BatchChannel))
		}
	}
	if c.stream != "stream" || c.durable != "dur" {
		t.Errorf("stream/durable = %q/%q, want stream/dur", c.stream, c.durable)
	}
	if c.maxAckPending != 11 || c.ackWait != 3*time.Second || c.maxDeliver != 4 {
		t.Errorf("maxAckPending/ackWait/maxDeliver = %d/%v/%d, want 11/3s/4", c.maxAckPending, c.ackWait, c.maxDeliver)
	}
}

func TestNewNATSConsumerWithOptsDefaults(t *testing.T) {
	cfg := &NATSConsumerConfig{
		Servers: []string{"nats://127.0.0.1:4222"},
		Stream:  "stream",
		Durable: "dur",
		Topics:  []string{"a.b"},
	}
	nc, err := NewNATSConsumerWithOpts(context.Background(), "test", cfg)
	if err != nil {
		t.Fatalf("NewNATSConsumerWithOpts() error = %v", err)
	}
	c := nc.(*consumer)
	defer c.cancel()

	if c.maxAckPending != DefaultAckPending || c.ackWait != DefaultAckWait || c.maxDeliver != DefaultDeliverAttempts {
		t.Errorf("maxAckPending/ackWait/maxDeliver = %d/%v/%d, want %d/%v/%d",
			c.maxAckPending, c.ackWait, c.maxDeliver, DefaultAckPending, DefaultAckWait, DefaultDeliverAttempts)
	}
	if got := cap(c.GetTopics()[0].BatchChannel); got != DefaultQueueCapacity {
		t.Errorf("batch channel capacity = %d, want %d", got, DefaultQueueCapacity)
	}
}

func TestNewNATSConsumerWithOptsNilConfig(t *testing.T) {
	if _, err := NewNATSConsumerWithOpts(context.Background(), "test", nil); err == nil {
		t.Error("expected an error for nil config")
	}
}

// fakeConsumer implements only the jetstream.Consumer methods used by
// connectToConsumer.
type fakeConsumer struct {
	jetstream.Consumer
	info    *jetstream.ConsumerInfo
	infoErr error
}

func (f *fakeConsumer) CachedInfo() *jetstream.ConsumerInfo { return f.info }

func (f *fakeConsumer) Info(context.Context) (*jetstream.ConsumerInfo, error) {
	return f.info, f.infoErr
}

// fakeJetStream implements only the jetstream.JetStream methods used by
// connectToConsumer and records the configs it is asked to apply.
type fakeJetStream struct {
	jetstream.JetStream
	existing  *fakeConsumer
	lookupErr error
	writeErr  error
	created   []jetstream.ConsumerConfig
	updated   []jetstream.ConsumerConfig
}

func (f *fakeJetStream) Consumer(context.Context, string, string) (jetstream.Consumer, error) {
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	return f.existing, nil
}

func (f *fakeJetStream) CreateConsumer(_ context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if f.writeErr != nil {
		return nil, f.writeErr
	}
	f.created = append(f.created, cfg)
	return &fakeConsumer{info: &jetstream.ConsumerInfo{Stream: stream, Name: cfg.Durable, Config: cfg}}, nil
}

func (f *fakeJetStream) UpdateConsumer(_ context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if f.writeErr != nil {
		return nil, f.writeErr
	}
	f.updated = append(f.updated, cfg)
	return &fakeConsumer{info: &jetstream.ConsumerInfo{Stream: stream, Name: cfg.Durable, Config: cfg}}, nil
}

func newTestConsumer(topics ...string) *consumer {
	c := &consumer{
		ctx:           context.Background(),
		stream:        "stream",
		durable:       "dur",
		ackWait:       10 * time.Second,
		maxAckPending: 512,
		maxDeliver:    5,
	}
	for _, topic := range topics {
		c.topics = append(c.topics, TopicDescr{Name: topic})
	}
	return c
}

func existingConsumer(cfg jetstream.ConsumerConfig) *fakeConsumer {
	return &fakeConsumer{info: &jetstream.ConsumerInfo{Stream: "stream", Name: cfg.Durable, Config: cfg}}
}

func TestConnectToConsumerCreatesMissingConsumer(t *testing.T) {
	tests := []struct {
		name         string
		topics       []string
		wantSubject  string
		wantSubjects []string
	}{
		{name: "single topic", topics: []string{"a.b"}, wantSubject: "a.b"},
		{name: "multiple topics are sorted", topics: []string{"c.d", "a.b"}, wantSubjects: []string{"a.b", "c.d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			js := &fakeJetStream{lookupErr: jetstream.ErrConsumerNotFound}
			c := newTestConsumer(tt.topics...)
			got, err := c.connectToConsumer(js)
			if err != nil || got == nil {
				t.Fatalf("connectToConsumer() = (%v, %v), want a consumer", got, err)
			}
			if len(js.created) != 1 || len(js.updated) != 0 {
				t.Fatalf("created/updated = %d/%d, want 1/0", len(js.created), len(js.updated))
			}
			cfg := js.created[0]
			if cfg.Durable != "dur" || cfg.AckPolicy != jetstream.AckExplicitPolicy ||
				cfg.DeliverPolicy != jetstream.DeliverAllPolicy || cfg.AckWait != 10*time.Second ||
				cfg.MaxAckPending != 512 || cfg.MaxDeliver != 5 {
				t.Errorf("unexpected consumer config: %+v", cfg)
			}
			if cfg.FilterSubject != tt.wantSubject || !reflect.DeepEqual(cfg.FilterSubjects, tt.wantSubjects) {
				t.Errorf("filters = %q/%q, want %q/%q", cfg.FilterSubject, cfg.FilterSubjects, tt.wantSubject, tt.wantSubjects)
			}
		})
	}
}

func TestConnectToConsumerExistingUpToDate(t *testing.T) {
	existing := baseConsumerCfg()
	existing.FilterSubjects = []string{"c.d", "a.b"} // order differs from the desired config
	js := &fakeJetStream{existing: existingConsumer(existing)}
	c := newTestConsumer("a.b", "c.d")
	if _, err := c.connectToConsumer(js); err != nil {
		t.Fatalf("connectToConsumer() error = %v", err)
	}
	if len(js.created) != 0 || len(js.updated) != 0 {
		t.Errorf("created/updated = %d/%d, want 0/0", len(js.created), len(js.updated))
	}
}

func TestConnectToConsumerUpdatesChangedConsumer(t *testing.T) {
	tests := []struct {
		name         string
		mutate       func(*jetstream.ConsumerConfig)
		topics       []string
		wantSubject  string
		wantSubjects []string
	}{
		{
			name:         "topic set changed",
			mutate:       func(c *jetstream.ConsumerConfig) { c.FilterSubjects = []string{"a.b", "x.y"} },
			topics:       []string{"c.d", "a.b"},
			wantSubjects: []string{"c.d", "a.b"},
		},
		{
			name:        "multiple topics narrowed to one",
			mutate:      func(*jetstream.ConsumerConfig) {},
			topics:      []string{"a.b"},
			wantSubject: "a.b",
		},
		{
			name:         "ack wait changed",
			mutate:       func(c *jetstream.ConsumerConfig) { c.AckWait = time.Second },
			topics:       []string{"a.b", "c.d"},
			wantSubjects: []string{"a.b", "c.d"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := baseConsumerCfg()
			tt.mutate(&existing)
			js := &fakeJetStream{existing: existingConsumer(existing)}
			c := newTestConsumer(tt.topics...)
			if _, err := c.connectToConsumer(js); err != nil {
				t.Fatalf("connectToConsumer() error = %v", err)
			}
			if len(js.created) != 0 || len(js.updated) != 1 {
				t.Fatalf("created/updated = %d/%d, want 0/1", len(js.created), len(js.updated))
			}
			cfg := js.updated[0]
			if cfg.FilterSubject != tt.wantSubject || !reflect.DeepEqual(cfg.FilterSubjects, tt.wantSubjects) {
				t.Errorf("filters = %q/%q, want %q/%q", cfg.FilterSubject, cfg.FilterSubjects, tt.wantSubject, tt.wantSubjects)
			}
			if cfg.AckWait != 10*time.Second {
				t.Errorf("AckWait = %v, want the configured 10s", cfg.AckWait)
			}
		})
	}
}

func TestConnectToConsumerIncompatibleExisting(t *testing.T) {
	existing := baseConsumerCfg()
	existing.AckPolicy = jetstream.AckNonePolicy
	js := &fakeJetStream{existing: existingConsumer(existing)}
	c := newTestConsumer("a.b", "c.d")
	if _, err := c.connectToConsumer(js); err == nil {
		t.Fatal("expected an error for an incompatible existing consumer")
	}
	if len(js.created) != 0 || len(js.updated) != 0 {
		t.Errorf("created/updated = %d/%d, want 0/0", len(js.created), len(js.updated))
	}
}

func TestConnectToConsumerErrors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name string
		js   *fakeJetStream
	}{
		{name: "lookup fails", js: &fakeJetStream{lookupErr: boom}},
		{name: "create fails", js: &fakeJetStream{lookupErr: jetstream.ErrConsumerNotFound, writeErr: boom}},
		{
			name: "info fails",
			js: func() *fakeJetStream {
				e := existingConsumer(baseConsumerCfg())
				e.infoErr = boom
				return &fakeJetStream{existing: e}
			}(),
		},
		{
			name: "update fails",
			js: func() *fakeJetStream {
				e := baseConsumerCfg()
				e.AckWait = time.Second
				return &fakeJetStream{existing: existingConsumer(e), writeErr: boom}
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestConsumer("a.b", "c.d")
			got, err := c.connectToConsumer(tt.js)
			if !errors.Is(err, boom) || got != nil {
				t.Errorf("connectToConsumer() = (%v, %v), want (nil, boom)", got, err)
			}
		})
	}
}

// statefulJetStream emulates a server holding durable consumers by name, so
// tests can observe what connectToConsumers creates and updates per durable.
type statefulJetStream struct {
	jetstream.JetStream
	configs   map[string]jetstream.ConsumerConfig
	lookupErr map[string]error
	infoErr   map[string]error
	writeErr  map[string]error
	created   []string
	updated   []string
}

func newStatefulJetStream() *statefulJetStream {
	return &statefulJetStream{
		configs:   map[string]jetstream.ConsumerConfig{},
		lookupErr: map[string]error{},
		infoErr:   map[string]error{},
		writeErr:  map[string]error{},
	}
}

func (f *statefulJetStream) handle(stream, durable string) *fakeConsumer {
	cfg := f.configs[durable]
	return &fakeConsumer{
		info:    &jetstream.ConsumerInfo{Stream: stream, Name: durable, Config: cfg},
		infoErr: f.infoErr[durable],
	}
}

func (f *statefulJetStream) Consumer(_ context.Context, stream, durable string) (jetstream.Consumer, error) {
	if err := f.lookupErr[durable]; err != nil {
		return nil, err
	}
	if _, ok := f.configs[durable]; !ok {
		return nil, jetstream.ErrConsumerNotFound
	}
	return f.handle(stream, durable), nil
}

func (f *statefulJetStream) CreateConsumer(_ context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if err := f.writeErr[cfg.Durable]; err != nil {
		return nil, err
	}
	f.configs[cfg.Durable] = cfg
	f.created = append(f.created, cfg.Durable)
	return f.handle(stream, cfg.Durable), nil
}

func (f *statefulJetStream) UpdateConsumer(_ context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if err := f.writeErr[cfg.Durable]; err != nil {
		return nil, err
	}
	f.configs[cfg.Durable] = cfg
	f.updated = append(f.updated, cfg.Durable)
	return f.handle(stream, cfg.Durable), nil
}

func TestDurableFor(t *testing.T) {
	if got, want := durableFor("dur", "a.b"), durableFor("dur", "a.b"); got != want {
		t.Errorf("durableFor is not stable: %q != %q", got, want)
	}
	// Replacing dots with underscores would make these collide.
	if durableFor("dur", "a.b_c") == durableFor("dur", "a_b.c") {
		t.Error("durableFor collides for a.b_c and a_b.c")
	}
	if durableFor("one", "a.b") == durableFor("two", "a.b") {
		t.Error("durableFor ignores the base durable name")
	}
	for _, filter := range []string{"a.b", "a.*", "a.>", ">"} {
		if name := durableFor("dur", filter); strings.ContainsAny(name, ".*> \\t/\\\\") {
			t.Errorf("durableFor(%q) = %q contains characters invalid in a consumer name", filter, name)
		}
	}
}

func TestConnectToConsumersCreatesOnePerFilter(t *testing.T) {
	js := newStatefulJetStream()
	c := newTestConsumer("c.d", "a.*", "a.b.c")
	got, err := c.connectToConsumers(js)
	if err != nil {
		t.Fatalf("connectToConsumers() error = %v", err)
	}
	if len(got) != 3 || len(js.created) != 3 || len(js.updated) != 0 {
		t.Fatalf("consumers/created/updated = %d/%d/%d, want 3/3/0", len(got), len(js.created), len(js.updated))
	}
	for _, filter := range []string{"c.d", "a.*", "a.b.c"} {
		if got[filter] == nil {
			t.Errorf("no consumer returned for filter %q", filter)
		}
		durable := durableFor("dur", filter)
		cfg, ok := js.configs[durable]
		if !ok {
			t.Errorf("durable %q for filter %q was not created", durable, filter)
			continue
		}
		if cfg.FilterSubject != filter || len(cfg.FilterSubjects) != 0 {
			t.Errorf("durable %q filters = %q/%q, want only FilterSubject %q", durable, cfg.FilterSubject, cfg.FilterSubjects, filter)
		}
		if cfg.AckPolicy != jetstream.AckExplicitPolicy || cfg.DeliverPolicy != jetstream.DeliverAllPolicy ||
			cfg.AckWait != 10*time.Second || cfg.MaxAckPending != 512 || cfg.MaxDeliver != 5 {
			t.Errorf("durable %q has unexpected config: %+v", durable, cfg)
		}
	}
}

func TestConnectToConsumersIsIdempotent(t *testing.T) {
	js := newStatefulJetStream()
	c := newTestConsumer("a.b", "c.d")
	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("first connectToConsumers() error = %v", err)
	}
	js.created = nil
	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("second connectToConsumers() error = %v", err)
	}
	if len(js.created) != 0 || len(js.updated) != 0 {
		t.Errorf("second run created/updated = %d/%d, want 0/0", len(js.created), len(js.updated))
	}
}

func TestConnectToConsumersUpdatesOnlyChangedDurable(t *testing.T) {
	js := newStatefulJetStream()
	c := newTestConsumer("a.b", "c.d")
	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("connectToConsumers() error = %v", err)
	}
	js.created = nil

	changed := durableFor("dur", "c.d")
	cfg := js.configs[changed]
	cfg.AckWait = time.Second
	js.configs[changed] = cfg

	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("connectToConsumers() error = %v", err)
	}
	if len(js.created) != 0 || !reflect.DeepEqual(js.updated, []string{changed}) {
		t.Fatalf("created/updated = %q/%q, want none/[%q]", js.created, js.updated, changed)
	}
	if got := js.configs[changed]; got.FilterSubject != "c.d" || len(got.FilterSubjects) != 0 || got.AckWait != 10*time.Second {
		t.Errorf("updated config = %+v, want single filter c.d and AckWait 10s", got)
	}
	if got := js.configs[durableFor("dur", "a.b")]; got.FilterSubject != "a.b" {
		t.Errorf("unchanged durable was modified: %+v", got)
	}
}

func TestConnectToConsumersIgnoresLegacySharedDurable(t *testing.T) {
	js := newStatefulJetStream()
	legacy := baseConsumerCfg()
	legacy.Durable = "dur"
	js.configs["dur"] = legacy

	c := newTestConsumer("a.b", "c.d")
	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("connectToConsumers() error = %v", err)
	}
	if !reflect.DeepEqual(js.configs["dur"], legacy) {
		t.Errorf("the shared durable was modified: %+v", js.configs["dur"])
	}
	if len(js.created) != 2 {
		t.Errorf("created = %d consumers, want 2", len(js.created))
	}
}

func TestConnectToConsumersErrors(t *testing.T) {
	boom := errors.New("boom")
	filter := "c.d"
	durable := durableFor("dur", filter)
	tests := []struct {
		name   string
		setup  func(*statefulJetStream)
		wantIs error
	}{
		{
			name:   "lookup fails",
			setup:  func(js *statefulJetStream) { js.lookupErr[durable] = boom },
			wantIs: boom,
		},
		{
			name:   "create fails",
			setup:  func(js *statefulJetStream) { js.writeErr[durable] = boom },
			wantIs: boom,
		},
		{
			name: "info fails",
			setup: func(js *statefulJetStream) {
				js.configs[durable] = baseConsumerCfg()
				js.infoErr[durable] = boom
			},
			wantIs: boom,
		},
		{
			name: "update fails",
			setup: func(js *statefulJetStream) {
				cfg := baseConsumerCfg()
				cfg.Durable = durable
				cfg.FilterSubject, cfg.FilterSubjects = filter, nil
				cfg.AckWait = time.Second
				js.configs[durable] = cfg
				js.writeErr[durable] = boom
			},
			wantIs: boom,
		},
		{
			name: "incompatible existing consumer",
			setup: func(js *statefulJetStream) {
				cfg := baseConsumerCfg()
				cfg.Durable = durable
				cfg.FilterSubject, cfg.FilterSubjects = filter, nil
				cfg.AckPolicy = jetstream.AckNonePolicy
				js.configs[durable] = cfg
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			js := newStatefulJetStream()
			tt.setup(js)
			c := newTestConsumer("a.b", filter)
			got, err := c.connectToConsumers(js)
			if err == nil || got != nil {
				t.Fatalf("connectToConsumers() = (%v, %v), want (nil, error)", got, err)
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("error %v does not wrap %v", err, tt.wantIs)
			}
			if msg := err.Error(); !strings.Contains(msg, filter) || !strings.Contains(msg, durable) {
				t.Errorf("error %q should name the filter %q and durable %q", msg, filter, durable)
			}
		})
	}
}

// fakeMsg implements the jetstream.Msg methods used by the topic processor
// and records how it was acknowledged.
type fakeMsg struct {
	jetstream.Msg
	ts      time.Time
	metaErr error
	ackErr  error
	nakErr  error
	mu      sync.Mutex
	acks    int
	naks    int
}

func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	if m.metaErr != nil {
		return nil, m.metaErr
	}
	return &jetstream.MsgMetadata{Timestamp: m.ts}, nil
}

func (m *fakeMsg) Ack() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acks++
	return m.ackErr
}

func (m *fakeMsg) Nak() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.naks++
	return m.nakErr
}

func (m *fakeMsg) NakWithDelay(time.Duration) error { return m.Nak() }

func (m *fakeMsg) counts() (acks, naks int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acks, m.naks
}

func freshMsg() *fakeMsg { return &fakeMsg{ts: time.Now()} }

type fakeBatch struct {
	msgs chan jetstream.Msg
	err  error
}

func newFakeBatch(msgs []*fakeMsg, err error) *fakeBatch {
	return newFakeBatchWithNil(msgs, err, false)
}

// newFakeBatchWithNil optionally appends a nil message, which a fetch should
// never return but the processor must survive and count.
func newFakeBatchWithNil(msgs []*fakeMsg, err error, withNil bool) *fakeBatch {
	b := &fakeBatch{msgs: make(chan jetstream.Msg, len(msgs)+1), err: err}
	for _, m := range msgs {
		b.msgs <- m
	}
	if withNil {
		b.msgs <- nil
	}
	close(b.msgs)
	return b
}

func (b *fakeBatch) Messages() <-chan jetstream.Msg { return b.msgs }
func (b *fakeBatch) Error() error                   { return b.err }

type fetchStep struct {
	msgs     []*fakeMsg
	withNil  bool  // also return a nil message
	err      error // returned by Fetch itself
	batchErr error // reported by the batch after its messages are drained
}

// fetchConsumer replays scripted fetch results, then behaves like an idle
// consumer whose fetches time out with an empty batch.
type fetchConsumer struct {
	jetstream.Consumer
	mu    sync.Mutex
	steps []fetchStep
	calls int
}

func (f *fetchConsumer) Fetch(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	f.mu.Lock()
	f.calls++
	if len(f.steps) == 0 {
		f.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		return newFakeBatch(nil, nil), nil
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	f.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	return newFakeBatchWithNil(s.msgs, s.batchErr, s.withNil), nil
}

func newProcessorConsumer(ackWait time.Duration) *consumer {
	ctx, cancel := context.WithCancel(context.Background())
	return &consumer{
		ctx:              ctx,
		cancel:           cancel,
		ackWait:          ackWait,
		maxAckPending:    512,
		maxMessageAge:    time.Minute,
		reliableDelivery: true,
		startCalled:      true,
		drainCh:          make(chan struct{}),
		connectionState:  make(chan natsConnectionState, 1),
		done:             make(chan struct{}),
		topicStats:       map[string]*natsTopicStats{"topic": {}},
	}
}

func runProcessor(c *consumer, fc *fetchConsumer, batchCh chan []Message) <-chan struct{} {
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		c.topicProcessor("topic", fc, batchCh)
	}()
	return finished
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func recvBatch(t *testing.T, ch <-chan []Message) []Message {
	t.Helper()
	select {
	case b := <-ch:
		return b
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a batch")
		return nil
	}
}

func TestWaitResult(t *testing.T) {
	boom := errors.New("boom")
	t.Run("buffered result wins over an expired deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ch := make(chan error, 1)
		ch <- boom
		if err, ok := waitResult(ctx, ch); !ok || !errors.Is(err, boom) {
			t.Errorf("waitResult() = (%v, %v), want (boom, true)", err, ok)
		}
	})
	t.Run("waits for a late result", func(t *testing.T) {
		ch := make(chan error, 1)
		go func() {
			time.Sleep(20 * time.Millisecond)
			ch <- nil
		}()
		if err, ok := waitResult(context.Background(), ch); !ok || err != nil {
			t.Errorf("waitResult() = (%v, %v), want (nil, true)", err, ok)
		}
	})
	t.Run("gives up at the deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, ok := waitResult(ctx, make(chan error, 1)); ok {
			t.Error("waitResult() reported a result when none was sent")
		}
	})
}

func TestResolveBatch(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	m1, m2, m3 := freshMsg(), freshMsg(), freshMsg()
	batch := []Message{
		{Msg: m1, AckCh: make(chan error, 1)},
		{Msg: m2, AckCh: make(chan error, 1)},
		{Msg: m3, AckCh: make(chan error, 1)},
	}
	batch[0].AckCh <- nil
	batch[2].AckCh <- errors.New("failed") // message 2 never answers

	start := time.Now()
	c.resolveBatch(ackBatch{msgs: batch, deadline: start.Add(50 * time.Millisecond)})
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond || elapsed > time.Second {
		t.Errorf("resolveBatch took %v, want it to wait for the 50ms deadline", elapsed)
	}
	if a, n := m1.counts(); a != 1 || n != 0 {
		t.Errorf("message 1 acks/naks = %d/%d, want 1/0", a, n)
	}
	if a, n := m2.counts(); a != 0 || n != 0 {
		t.Errorf("message 2 acks/naks = %d/%d, want 0/0 (left to the server)", a, n)
	}
	// The result of message 3 was buffered, so it must still be honored
	// after waiting out the deadline on message 2.
	if a, n := m3.counts(); a != 0 || n != 1 {
		t.Errorf("message 3 acks/naks = %d/%d, want 0/1", a, n)
	}
}

func TestResolveBatchReturnsOnceAllResolved(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	m := freshMsg()
	msg := Message{Msg: m, AckCh: make(chan error, 1)}
	msg.AckCh <- nil

	start := time.Now()
	c.resolveBatch(ackBatch{msgs: []Message{msg}, deadline: start.Add(10 * time.Second)})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("resolveBatch took %v, want it to return immediately", elapsed)
	}
	if a, _ := m.counts(); a != 1 {
		t.Errorf("acks = %d, want 1", a)
	}
}

func TestAckLoop(t *testing.T) {
	t.Run("resolves queued batches then exits when the ledger closes", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		defer c.cancel()
		ledger := make(chan ackBatch, 2)
		ackDone := make(chan struct{})
		var msgs []*fakeMsg
		for i := 0; i < 2; i++ {
			m := freshMsg()
			msgs = append(msgs, m)
			ch := make(chan error, 1)
			ch <- nil
			ledger <- ackBatch{msgs: []Message{{Msg: m, AckCh: ch}}, deadline: time.Now().Add(time.Second)}
		}
		close(ledger)
		go c.ackLoop(ledger, ackDone)
		waitClosed(t, ackDone, "ackLoop to finish")
		for i, m := range msgs {
			if a, _ := m.counts(); a != 1 {
				t.Errorf("batch %d acks = %d, want 1", i, a)
			}
		}
	})
	t.Run("exits when the context is cancelled", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		ackDone := make(chan struct{})
		go c.ackLoop(make(chan ackBatch), ackDone)
		c.cancel()
		waitClosed(t, ackDone, "ackLoop to finish")
	})
}

func TestTopicProcessorDeliversAndAcknowledges(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	m1, m2 := freshMsg(), freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{m1, m2}}}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)

	batch := recvBatch(t, batchCh)
	if len(batch) != 2 {
		t.Fatalf("batch has %d messages, want 2", len(batch))
	}
	batch[0].AckCh <- nil
	batch[1].AckCh <- errors.New("failed")
	eventually(t, "ack and nak", func() bool {
		a1, _ := m1.counts()
		_, n2 := m2.counts()
		return a1 == 1 && n2 == 1
	})

	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
}

func TestTopicProcessorIdleFetchesDeliverNothing(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, &fetchConsumer{}, batchCh)

	time.Sleep(50 * time.Millisecond)
	select {
	case b := <-batchCh:
		t.Fatalf("received %d messages from an idle consumer", len(b))
	default:
	}
	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
}

func TestTopicProcessorRejectsExpiredAndInvalidMessages(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	fresh := freshMsg()
	expired := &fakeMsg{ts: time.Now().Add(-2 * c.maxMessageAge)}
	broken := &fakeMsg{metaErr: errors.New("bad metadata")}
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{expired, fresh, broken}}}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)

	batch := recvBatch(t, batchCh)
	if len(batch) != 1 || batch[0].Msg != jetstream.Msg(fresh) {
		t.Fatalf("batch = %d messages, want only the fresh one", len(batch))
	}
	// Expiry is a deliberate discard and is acked, otherwise it would be
	// redelivered over and over. Unparseable metadata is naked with a delay.
	if a, n := expired.counts(); a != 1 || n != 0 {
		t.Errorf("expired message acks/naks = %d/%d, want 1/0", a, n)
	}
	if a, n := broken.counts(); a != 0 || n != 1 {
		t.Errorf("invalid message acks/naks = %d/%d, want 0/1", a, n)
	}
	batch[0].AckCh <- nil
	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
}

func TestTopicProcessorDrainWaitsForInFlightAcks(t *testing.T) {
	c := newProcessorConsumer(2 * time.Second)
	defer c.cancel()
	m := freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{m}}}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)
	batch := recvBatch(t, batchCh)

	close(c.drainCh)
	select {
	case <-finished:
		t.Fatal("the processor returned while a message was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	batch[0].AckCh <- nil
	waitClosed(t, finished, "the processor to finish after the ack")
	if a, _ := m.counts(); a != 1 {
		t.Errorf("acks = %d, want 1 before the processor returned", a)
	}
}

func TestTopicProcessorDrainIsBoundedByAckDeadline(t *testing.T) {
	c := newProcessorConsumer(200 * time.Millisecond) // deadline: 160ms after the fetch
	defer c.cancel()
	m := freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{m}}}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)
	recvBatch(t, batchCh) // downstream never answers

	close(c.drainCh)
	waitClosed(t, finished, "the processor to give up on the unanswered message")
	if a, n := m.counts(); a != 0 || n != 0 {
		t.Errorf("acks/naks = %d/%d, want 0/0 for an unanswered message", a, n)
	}
}

func TestTopicProcessorStopsFetchingWhenDraining(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	fc := &fetchConsumer{}
	finished := runProcessor(c, fc, make(chan []Message, 4))
	eventually(t, "the first fetch", func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return fc.calls > 0
	})

	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
	fc.mu.Lock()
	calls := fc.calls
	fc.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.calls != calls {
		t.Errorf("fetch called %d more times after draining", fc.calls-calls)
	}
}

func TestTopicProcessorExits(t *testing.T) {
	t.Run("on context cancellation", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		finished := runProcessor(c, &fetchConsumer{}, make(chan []Message, 1))
		c.cancel()
		waitClosed(t, finished, "the processor to exit")
	})
	t.Run("on a closed connection", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		defer c.cancel()
		fc := &fetchConsumer{steps: []fetchStep{{err: nats.ErrConnectionClosed}}}
		finished := runProcessor(c, fc, make(chan []Message, 1))
		waitClosed(t, finished, "the processor to exit")
	})
	t.Run("while blocked on a full batch channel", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{freshMsg()}}}}
		batchCh := make(chan []Message) // nobody reads
		finished := runProcessor(c, fc, batchCh)
		time.Sleep(30 * time.Millisecond)
		c.cancel()
		waitClosed(t, finished, "the processor to exit")
	})
}

func TestFetchBackoff(t *testing.T) {
	for failures := -1; failures <= 20; failures++ {
		want := fetchBackoffMin << min(max(failures, 0), 6)
		want = min(want, fetchBackoffMax)
		for i := 0; i < 50; i++ {
			got := fetchBackoff(failures)
			if got < want/2 || got >= want {
				t.Fatalf("fetchBackoff(%d) = %v, want in [%v, %v)", failures, got, want/2, want)
			}
		}
	}
	if got := fetchBackoff(1000); got >= fetchBackoffMax {
		t.Errorf("fetchBackoff(1000) = %v, want below the %v cap", got, fetchBackoffMax)
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), 10*time.Millisecond) {
		t.Error("sleepCtx() = false, want true after the full duration")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, 5*time.Second) || time.Since(start) > time.Second {
		t.Error("sleepCtx() should return false right away for a cancelled context")
	}
}

func TestWaitTimeout(t *testing.T) {
	var done sync.WaitGroup
	if !waitTimeout(&done, time.Second) {
		t.Error("waitTimeout() = false for an empty wait group")
	}
	var stuck sync.WaitGroup
	stuck.Add(1)
	defer stuck.Done()
	if waitTimeout(&stuck, 20*time.Millisecond) {
		t.Error("waitTimeout() = true for a wait group that never finishes")
	}
}

func setStopTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := stopTimeout
	stopTimeout = d
	t.Cleanup(func() { stopTimeout = old })
}

func TestFinish(t *testing.T) {
	t.Run("waits for the processors", func(t *testing.T) {
		setStopTimeout(t, 2*time.Second)
		c := newProcessorConsumer(time.Second)
		c.wg.Add(1)
		go func() {
			<-c.ctx.Done() // processors stop because finish cancels the context
			time.Sleep(30 * time.Millisecond)
			c.wg.Done()
		}()
		start := time.Now()
		c.finish()
		if time.Since(start) < 30*time.Millisecond {
			t.Error("finish returned before the processors stopped")
		}
		waitClosed(t, c.done, "done to be closed")
	})
	t.Run("is bounded by the stop timeout", func(t *testing.T) {
		setStopTimeout(t, 50*time.Millisecond)
		c := newProcessorConsumer(time.Second)
		c.wg.Add(1)
		defer c.wg.Done()
		start := time.Now()
		c.finish()
		if elapsed := time.Since(start); elapsed < 40*time.Millisecond || elapsed > 2*time.Second {
			t.Errorf("finish took %v, want about the 50ms stop timeout", elapsed)
		}
		waitClosed(t, c.done, "done to be closed")
	})
}

func TestLoopFinishesOnClosedEvent(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	go c.loop()
	c.connectionState <- closed
	waitClosed(t, c.done, "done to be closed")
	if c.ctx.Err() == nil {
		t.Error("context was not cancelled by the final cleanup")
	}
}

func TestLoopFinishesOnContextCancel(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	go c.loop()
	c.cancel()
	waitClosed(t, c.done, "done to be closed")
}

func TestStopSignalsDrainOnceAndWaitsForClosed(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	go c.loop()

	stopped := make(chan struct{}, 2)
	for i := 0; i < 2; i++ { // a repeated Stop must not close drainCh twice
		go func() {
			c.Stop()
			stopped <- struct{}{}
		}()
	}
	waitClosed(t, c.drainCh, "drainCh to be closed")
	select {
	case <-stopped:
		t.Fatal("Stop returned before the consumer was closed")
	case <-time.After(30 * time.Millisecond):
	}

	c.connectionState <- closed
	for i := 0; i < 2; i++ {
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("Stop did not return after the closed event")
		}
	}
}

func TestStopWithoutStartIsNoop(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	c.startCalled = false
	c.Stop()
	select {
	case <-c.drainCh:
		t.Error("Stop signalled drain for a consumer that was never started")
	default:
	}
}

func TestClassifyFetchError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want fetchAction
	}{
		{name: "no heartbeat", err: jetstream.ErrNoHeartbeat, want: fetchRetry},
		{name: "leadership change", err: jetstream.ErrConsumerLeadershipChanged, want: fetchRetry},
		{name: "server shutdown", err: jetstream.ErrServerShutdown, want: fetchRetry},
		{name: "batch completed", err: jetstream.ErrBatchCompleted, want: fetchRetry},
		{name: "pin id mismatch", err: jetstream.ErrPinIDMismatch, want: fetchRetry},
		{name: "no responders", err: nats.ErrNoResponders, want: fetchRetry},
		{name: "timeout", err: nats.ErrTimeout, want: fetchRetry},
		{name: "disconnected", err: nats.ErrDisconnected, want: fetchRetry},
		{name: "reconnect buffer exceeded", err: nats.ErrReconnectBufExceeded, want: fetchRetry},
		{name: "wrapped transient error", err: fmt.Errorf("fetch: %w", jetstream.ErrNoHeartbeat), want: fetchRetry},
		{name: "consumer deleted", err: jetstream.ErrConsumerDeleted, want: fetchAbort},
		{name: "bad request", err: jetstream.ErrBadRequest, want: fetchAbort},
		{name: "invalid option", err: jetstream.ErrInvalidOption, want: fetchAbort},
		{name: "connection closed", err: nats.ErrConnectionClosed, want: fetchAbort},
		{name: "connection draining", err: nats.ErrConnectionDraining, want: fetchAbort},
		{name: "jetstream not enabled", err: jetstream.ErrJetStreamNotEnabled, want: fetchAbort},
		{name: "unknown error", err: errors.New("nats: Exceeded MaxRequestBatch of 10"), want: fetchAbort},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyFetchError(tt.err); got != tt.want {
				t.Errorf("classifyFetchError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestHandleFetchError(t *testing.T) {
	t.Run("recoverable error is retried and counted", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		defer c.cancel()
		failures := 0
		if !c.handleFetchError("topic", jetstream.ErrNoHeartbeat, &failures) || failures != 1 {
			t.Errorf("handleFetchError() failures = %d, want it to retry with 1 failure", failures)
		}
	})
	t.Run("non-recoverable error aborts without waiting", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		defer c.cancel()
		failures := 0
		start := time.Now()
		if c.handleFetchError("topic", jetstream.ErrConsumerDeleted, &failures) {
			t.Error("handleFetchError() = true for a deleted consumer")
		}
		if failures != 0 || time.Since(start) > 100*time.Millisecond {
			t.Errorf("failures = %d after %v, want 0 and no backoff", failures, time.Since(start))
		}
	})
	t.Run("gives up after too many consecutive failures", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		defer c.cancel()
		failures := maxFetchFailures
		if c.handleFetchError("topic", jetstream.ErrNoHeartbeat, &failures) {
			t.Error("handleFetchError() = true past maxFetchFailures")
		}
	})
	t.Run("stops quietly on shutdown", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		failures := 0
		if c.handleFetchError("topic", nats.ErrConnectionClosed, &failures) {
			t.Error("handleFetchError() = true for a closed connection")
		}
		c.cancel()
		if c.handleFetchError("topic", jetstream.ErrNoHeartbeat, &failures) {
			t.Error("handleFetchError() = true after the context was cancelled")
		}
	})
	t.Run("backoff is cut short by cancellation", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		failures := 6 // backoff near the 5s cap
		go func() {
			time.Sleep(20 * time.Millisecond)
			c.cancel()
		}()
		start := time.Now()
		if c.handleFetchError("topic", jetstream.ErrNoHeartbeat, &failures) {
			t.Error("handleFetchError() = true although the context was cancelled")
		}
		if time.Since(start) > time.Second {
			t.Errorf("handleFetchError() blocked for %v", time.Since(start))
		}
	})
}

func batchChClosed(ch <-chan []Message) bool {
	select {
	case _, ok := <-ch:
		return !ok
	case <-time.After(3 * time.Second):
		return false
	}
}

func TestTopicProcessorAbortsOnNonRecoverableFetchError(t *testing.T) {
	for name, step := range map[string]fetchStep{
		"fetch call fails":   {err: jetstream.ErrConsumerDeleted},
		"batch ends with it": {batchErr: jetstream.ErrConsumerDeleted},
	} {
		t.Run(name, func(t *testing.T) {
			c := newProcessorConsumer(time.Second)
			defer c.cancel()
			batchCh := make(chan []Message, 4)
			finished := runProcessor(c, &fetchConsumer{steps: []fetchStep{step}}, batchCh)
			waitClosed(t, finished, "the processor to stop")
			if !batchChClosed(batchCh) {
				t.Error("batch channel was not closed, a downstream reader would wait forever")
			}
		})
	}
}

func TestTopicProcessorDeliversPartialBatchBeforeAborting(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	m := freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{m}, batchErr: jetstream.ErrConsumerDeleted}}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)

	batch := recvBatch(t, batchCh)
	if len(batch) != 1 {
		t.Fatalf("batch has %d messages, want the 1 received before the error", len(batch))
	}
	// The downstream answer arrives after the processor has decided to stop.
	// It must never block, and the in-flight ack must still be published.
	select {
	case batch[0].AckCh <- nil:
	case <-time.After(time.Second):
		t.Fatal("sending the result blocked the downstream application")
	}
	waitClosed(t, finished, "the processor to stop")
	if a, _ := m.counts(); a != 1 {
		t.Errorf("acks = %d, want the in-flight message acked before the processor returned", a)
	}
	if !batchChClosed(batchCh) {
		t.Error("batch channel was not closed")
	}
}

func TestTopicProcessorRetriesRecoverableFetchError(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	m := freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{
		{err: jetstream.ErrNoHeartbeat},
		{batchErr: jetstream.ErrConsumerLeadershipChanged},
		{msgs: []*fakeMsg{m}},
	}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)

	batch := recvBatch(t, batchCh)
	if len(batch) != 1 {
		t.Fatalf("batch has %d messages, want 1 after recovering from transient errors", len(batch))
	}
	batch[0].AckCh <- nil
	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
}

func TestTopicProcessorClosesBatchChannelOnExit(t *testing.T) {
	t.Run("on drain", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		defer c.cancel()
		batchCh := make(chan []Message, 1)
		finished := runProcessor(c, &fetchConsumer{}, batchCh)
		close(c.drainCh)
		waitClosed(t, finished, "the processor to drain")
		if !batchChClosed(batchCh) {
			t.Error("batch channel was not closed")
		}
	})
	t.Run("on context cancellation", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		batchCh := make(chan []Message, 1)
		finished := runProcessor(c, &fetchConsumer{}, batchCh)
		c.cancel()
		waitClosed(t, finished, "the processor to exit")
		if !batchChClosed(batchCh) {
			t.Error("batch channel was not closed")
		}
	})
}

func TestTopicProcessorDrainIsNotBlockedByAStalledReader(t *testing.T) {
	c := newProcessorConsumer(200 * time.Millisecond)
	defer c.cancel()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{freshMsg()}}}}
	batchCh := make(chan []Message) // downstream stopped reading
	finished := runProcessor(c, fc, batchCh)

	time.Sleep(30 * time.Millisecond) // let the processor block on the send
	close(c.drainCh)
	waitClosed(t, finished, "the drain to complete despite the stalled reader")
}

func topicCounters(c *consumer) NATSCounters {
	s, _ := c.GetTopicStats("topic")
	return s.NATSCounters
}

func TestCountUpdatesTopicAndConsumer(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	c.count("topic", ctrMessagesReceived)
	c.countN("topic", ctrMessagesReceived, 4)
	c.countN("topic", ctrMessagesFailed, 0) // a zero increment is a no-op
	c.count("unknown", ctrFetchErrors)      // only the consumer level is known

	if got := c.GetConsumerStats(); got.NATSMessagesReceivedTotal != 5 || got.NATSFetchErrorsTotal != 1 || got.NATSMessagesFailedTotal != 0 {
		t.Errorf("consumer counters = %+v", got.NATSCounters)
	}
	if got := topicCounters(c); got.NATSMessagesReceivedTotal != 5 || got.NATSFetchErrorsTotal != 0 {
		t.Errorf("topic counters = %+v", got)
	}
	if _, ok := c.GetTopicStats("unknown"); ok {
		t.Error("GetTopicStats() reported a topic that is not configured")
	}
}

func TestUpdateMaxMessageAge(t *testing.T) {
	var maxAge atomic.Int64
	now := time.Now()
	updateMaxMessageAge(&maxAge, now.Add(-10*time.Second), now)
	updateMaxMessageAge(&maxAge, now.Add(-3*time.Second), now) // younger, ignored
	updateMaxMessageAge(&maxAge, time.Time{}, now)             // unknown timestamp, ignored
	updateMaxMessageAge(&maxAge, now.Add(time.Hour), now)      // future timestamp, ignored
	if got := maxAge.Load(); got != 10 {
		t.Errorf("max age = %d, want 10", got)
	}
}

func TestStatsAreRegisteredPerTopicAndExported(t *testing.T) {
	cfg := &NATSConsumerConfig{
		Servers: []string{"nats://127.0.0.1:4222"},
		Stream:  "stream",
		Durable: "dur",
		Topics:  []string{"a.b", "c.d"},
	}
	nc, err := NewNATSConsumerWithOpts(context.Background(), "test", cfg)
	if err != nil {
		t.Fatalf("NewNATSConsumerWithOpts() error = %v", err)
	}
	c := nc.(*consumer)
	defer c.cancel()
	c.count("a.b", ctrMessagesDelivered)

	for _, topic := range []string{"a.b", "c.d"} {
		if _, ok := nc.GetTopicStats(topic); !ok {
			t.Errorf("no stats for configured topic %q", topic)
		}
	}
	raw, err := c.GetStatsJson()
	if err != nil {
		t.Fatalf("GetStatsJson() error = %v", err)
	}
	var out struct {
		ConsumerStats map[string]any
		TopicStats    map[string]map[string]any
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got := out.TopicStats["a.b"]["nats_messages_delivered_total"]; got != float64(1) {
		t.Errorf("topic a.b delivered = %v, want 1 (embedded counters must be flattened)", got)
	}
	for _, key := range []string{
		"nats_messages_received_total", "nats_fetch_errors_total", "nats_message_age_max_seconds",
		"nats_connected_total", "nats_slow_consumer_total", "nats_drain_timeouts_total",
	} {
		if _, ok := out.ConsumerStats[key]; !ok {
			t.Errorf("consumer stats are missing %q", key)
		}
	}
}

func TestTopicProcessorCountsMessageOutcomes(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	ok, failed := freshMsg(), freshMsg()
	expired := &fakeMsg{ts: time.Now().Add(-2 * c.maxMessageAge)}
	broken := &fakeMsg{metaErr: errors.New("bad metadata")}
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{ok, failed, expired, broken}, withNil: true}}}
	batchCh := make(chan []Message, 4)
	finished := runProcessor(c, fc, batchCh)

	batch := recvBatch(t, batchCh)
	batch[0].AckCh <- nil
	batch[1].AckCh <- errors.New("failed")
	eventually(t, "the results to be counted", func() bool {
		s := c.GetConsumerStats()
		return s.NATSMessagesProcessedTotal == 1 && s.NATSMessagesFailedTotal == 1 && s.NATSFetchTimeoutsTotal > 0
	})
	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")

	want := NATSCounters{
		NATSMessageNilTotal:        1,
		NATSMessagesReceivedTotal:  4,
		NATSMessagesExpiredTotal:   1,
		NATSMessagesInvalidTotal:   1,
		NATSMessagesDeliveredTotal: 2,
		NATSBatchesDeliveredTotal:  1,
		NATSMessagesProcessedTotal: 1,
		NATSMessagesFailedTotal:    1,
	}
	for name, got := range map[string]NATSCounters{"consumer": c.GetConsumerStats().NATSCounters, "topic": topicCounters(c)} {
		got.NATSFetchTimeoutsTotal = 0 // depends on how long the test waited
		if got != want {
			t.Errorf("%s counters = %+v, want %+v", name, got, want)
		}
	}
	if s := c.GetConsumerStats(); s.NATSMessageAgeMaxSeconds < int64(c.maxMessageAge/time.Second) {
		t.Errorf("max message age = %ds, want at least the age of the expired message", s.NATSMessageAgeMaxSeconds)
	}
}

func TestResolveBatchCountsAckProblems(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	ackFails := &fakeMsg{ts: time.Now(), ackErr: errors.New("ack failed")}
	nakFails := &fakeMsg{ts: time.Now(), nakErr: errors.New("nak failed")}
	silent := freshMsg()
	batch := []Message{
		{Msg: ackFails, AckCh: make(chan error, 1)},
		{Msg: nakFails, AckCh: make(chan error, 1)},
		{Msg: silent, AckCh: make(chan error, 1)},
	}
	batch[0].AckCh <- nil
	batch[1].AckCh <- errors.New("failed")
	c.resolveBatch(ackBatch{topic: "topic", msgs: batch, deadline: time.Now().Add(30 * time.Millisecond)})

	got := topicCounters(c)
	if got.NATSMessagesProcessedTotal != 1 || got.NATSMessageAckErrorsTotal != 1 ||
		got.NATSMessagesFailedTotal != 1 || got.NATSMessageNakErrorsTotal != 1 ||
		got.NATSMessagesAckTimeoutTotal != 1 {
		t.Errorf("counters = %+v", got)
	}
}

func TestTopicProcessorCountsUndeliveredOnDrain(t *testing.T) {
	c := newProcessorConsumer(200 * time.Millisecond)
	defer c.cancel()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{freshMsg(), freshMsg()}}}}
	finished := runProcessor(c, fc, make(chan []Message)) // nobody reads

	time.Sleep(30 * time.Millisecond)
	close(c.drainCh)
	waitClosed(t, finished, "the drain to complete")

	got := topicCounters(c)
	if got.NATSMessagesReceivedTotal != 2 || got.NATSMessagesUndeliveredTotal != 2 || got.NATSMessagesDeliveredTotal != 0 {
		t.Errorf("counters = %+v, want 2 received, 2 undelivered, 0 delivered", got)
	}
	// They were queued for acknowledgement before the hand-over failed, so
	// the ack loop reports them as unanswered.
	if got.NATSMessagesAckTimeoutTotal != 2 {
		t.Errorf("ack timeouts = %d, want 2", got.NATSMessagesAckTimeoutTotal)
	}
}

func TestHandleFetchErrorCounters(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		start int
		want  NATSCounters
	}{
		{
			name: "recoverable",
			err:  jetstream.ErrNoHeartbeat,
			want: NATSCounters{NATSFetchErrorsTotal: 1, NATSFetchRetriesTotal: 1},
		},
		{
			name: "non-recoverable",
			err:  jetstream.ErrConsumerDeleted,
			want: NATSCounters{NATSFetchErrorsTotal: 1, NATSFetchAbortedTotal: 1},
		},
		{
			name: "closed connection",
			err:  nats.ErrConnectionClosed,
			want: NATSCounters{NATSFetchErrorsTotal: 1, NATSFetchAbortedTotal: 1},
		},
		{
			name:  "retries exhausted",
			err:   jetstream.ErrNoHeartbeat,
			start: maxFetchFailures,
			want:  NATSCounters{NATSFetchErrorsTotal: 1, NATSFetchRetriesExhaustedTotal: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newProcessorConsumer(time.Second)
			defer c.cancel()
			failures := tt.start
			c.handleFetchError("topic", tt.err, &failures)
			if got := topicCounters(c); got != tt.want {
				t.Errorf("topic counters = %+v, want %+v", got, tt.want)
			}
			if got := c.GetConsumerStats().NATSCounters; got != tt.want {
				t.Errorf("consumer counters = %+v, want %+v", got, tt.want)
			}
		})
	}
	t.Run("shutdown is not counted as an error", func(t *testing.T) {
		c := newProcessorConsumer(time.Second)
		c.cancel()
		failures := 0
		c.handleFetchError("topic", jetstream.ErrNoHeartbeat, &failures)
		if got := topicCounters(c); got != (NATSCounters{}) {
			t.Errorf("counters = %+v, want none", got)
		}
	})
}

func TestTopicProcessorCountsFetchTimeoutsOnlyForEmptyFetches(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	defer c.cancel()
	expired := &fakeMsg{ts: time.Now().Add(-2 * c.maxMessageAge)}
	// A fetch that returned only an expired message is not a timeout, and the
	// scripted error stops the processor before any idle fetch is made.
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{expired}}, {err: jetstream.ErrConsumerDeleted}}}
	finished := runProcessor(c, fc, make(chan []Message, 1))
	waitClosed(t, finished, "the processor to stop")
	got := topicCounters(c)
	if got.NATSFetchTimeoutsTotal != 0 || got.NATSMessagesReceivedTotal != 1 || got.NATSMessagesExpiredTotal != 1 {
		t.Errorf("counters = %+v, want 1 received and expired message, no timeouts", got)
	}

	c2 := newProcessorConsumer(time.Second)
	defer c2.cancel()
	finished = runProcessor(c2, &fetchConsumer{}, make(chan []Message, 1))
	eventually(t, "an idle fetch to be counted", func() bool { return topicCounters(c2).NATSFetchTimeoutsTotal > 0 })
	close(c2.drainCh)
	waitClosed(t, finished, "the processor to drain")
}

func TestSetupCallbacksCountEvents(t *testing.T) {
	c := newProcessorConsumer(time.Second)
	c.cancel() // callbacks must not block on the state channel
	opts := nats.GetDefaultOptions()
	setupCallbacks(c, &opts)

	opts.DisconnectedErrCB(nil, errors.New("lost"))
	opts.ReconnectErrCB(nil, errors.New("still down"))
	opts.ReconnectErrCB(nil, errors.New("still down"))
	opts.AsyncErrorCB(nil, nil, nats.ErrSlowConsumer)
	opts.AsyncErrorCB(nil, nil, nats.ErrPermissionViolation)
	opts.AsyncErrorCB(nil, nil, errors.New("other"))
	opts.AsyncErrorCB(nil, nil, errors.New("other"))
	opts.LameDuckModeHandler(nil)

	got := c.GetConsumerStats()
	if got.NATSDisconnectedTotal != 1 || got.NATSReconnectErrorsTotal != 2 || got.NATSSlowConsumerTotal != 1 ||
		got.NATSPermissionViolations != 1 || got.NATSAsyncErrorsTotal != 2 || got.NATSLameDuckTotal != 1 {
		t.Errorf("connection counters = %+v", got)
	}
}

func TestConnectToConsumersCountsCreatedAndUpdated(t *testing.T) {
	js := newStatefulJetStream()
	c := newTestConsumer("a.b", "c.d")
	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("connectToConsumers() error = %v", err)
	}
	if got := c.GetConsumerStats(); got.NATSConsumerCreatedTotal != 2 || got.NATSConsumerUpdatedTotal != 0 {
		t.Errorf("created/updated = %d/%d, want 2/0", got.NATSConsumerCreatedTotal, got.NATSConsumerUpdatedTotal)
	}

	changed := durableFor("dur", "c.d")
	cfg := js.configs[changed]
	cfg.AckWait = time.Second
	js.configs[changed] = cfg
	if _, err := c.connectToConsumers(js); err != nil {
		t.Fatalf("connectToConsumers() error = %v", err)
	}
	if got := c.GetConsumerStats(); got.NATSConsumerCreatedTotal != 2 || got.NATSConsumerUpdatedTotal != 1 {
		t.Errorf("created/updated = %d/%d, want 2/1", got.NATSConsumerCreatedTotal, got.NATSConsumerUpdatedTotal)
	}
}

func TestFinishCountsStopTimeout(t *testing.T) {
	setStopTimeout(t, 30*time.Millisecond)
	c := newProcessorConsumer(time.Second)
	c.wg.Add(1)
	defer c.wg.Done()
	c.finish()
	if got := c.GetConsumerStats().NATSStopTimeoutsTotal; got != 1 {
		t.Errorf("stop timeouts = %d, want 1", got)
	}
}

func newNonReliableConsumer() *consumer {
	c := newProcessorConsumer(time.Second)
	c.reliableDelivery = false
	return c
}

func TestNonReliableAcksAfterHandOverAndIgnoresResults(t *testing.T) {
	c := newNonReliableConsumer()
	defer c.cancel()
	m := freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{m}}}}
	batchCh := make(chan []Message, 1)
	finished := runProcessor(c, fc, batchCh)

	batch := recvBatch(t, batchCh)
	if batch[0].AckCh == nil {
		t.Fatal("AckCh is nil, an application sending its result would block forever")
	}
	select {
	case batch[0].AckCh <- errors.New("failed"):
	case <-time.After(time.Second):
		t.Fatal("sending a result blocked the application")
	}
	eventually(t, "the message to be acked", func() bool { a, _ := m.counts(); return a == 1 })

	// Draining must not wait for an ack loop that does not exist.
	close(c.drainCh)
	start := time.Now()
	waitClosed(t, finished, "the processor to drain")
	if time.Since(start) > time.Second {
		t.Errorf("drain took %v in non-reliable mode", time.Since(start))
	}
	if a, n := m.counts(); a != 1 || n != 0 {
		t.Errorf("acks/naks = %d/%d, want 1/0, the failed result must not trigger a redelivery", a, n)
	}
	got := topicCounters(c)
	if got.NATSMessagesDeliveredTotal != 1 || got.NATSMessagesProcessedTotal != 0 || got.NATSMessagesFailedTotal != 0 {
		t.Errorf("counters = %+v, want 1 delivered and results not counted", got)
	}
}

func TestNonReliableDoesNotAckUndeliveredMessages(t *testing.T) {
	c := newNonReliableConsumer()
	defer c.cancel()
	m := freshMsg()
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{m}}}}
	finished := runProcessor(c, fc, make(chan []Message)) // nobody reads

	time.Sleep(30 * time.Millisecond)
	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
	if a, n := m.counts(); a != 0 || n != 0 {
		t.Errorf("acks/naks = %d/%d, want 0/0 so the server redelivers the dropped message", a, n)
	}
	if got := topicCounters(c); got.NATSMessagesUndeliveredTotal != 1 || got.NATSMessagesDeliveredTotal != 0 {
		t.Errorf("counters = %+v, want 1 undelivered", got)
	}
}

func TestNonReliableAcksExpiredMessagesAndCountsAckErrors(t *testing.T) {
	c := newNonReliableConsumer()
	defer c.cancel()
	expired := &fakeMsg{ts: time.Now().Add(-2 * c.maxMessageAge)}
	failing := &fakeMsg{ts: time.Now(), ackErr: errors.New("ack failed")}
	fc := &fetchConsumer{steps: []fetchStep{{msgs: []*fakeMsg{expired, failing}}}}
	batchCh := make(chan []Message, 1)
	finished := runProcessor(c, fc, batchCh)

	recvBatch(t, batchCh)
	eventually(t, "the acks", func() bool {
		a1, _ := expired.counts()
		a2, _ := failing.counts()
		return a1 == 1 && a2 == 1
	})
	close(c.drainCh)
	waitClosed(t, finished, "the processor to drain")
	if got := topicCounters(c); got.NATSMessageAckErrorsTotal != 1 || got.NATSMessagesExpiredTotal != 1 {
		t.Errorf("counters = %+v, want 1 expired and 1 ack error", got)
	}
}

func TestReliableDeliveryConfiguration(t *testing.T) {
	newCfg := func(reliable bool) *NATSConsumerConfig {
		return &NATSConsumerConfig{
			Servers:          []string{"nats://127.0.0.1:4222"},
			Stream:           "stream",
			Durable:          "dur",
			Topics:           []string{"a.b"},
			ReliableDelivery: reliable,
		}
	}
	tests := []struct {
		name string
		cfg  *NATSConsumerConfig
		opts []NATSConsumerOption
		want bool
	}{
		{name: "default is at most once", cfg: newCfg(false), want: false},
		{name: "config field", cfg: newCfg(true), want: true},
		{name: "option", cfg: newCfg(false), opts: []NATSConsumerOption{WithReliableDelivery(true)}, want: true},
		{name: "option disabled", cfg: newCfg(false), opts: []NATSConsumerOption{WithReliableDelivery(false)}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nc, err := NewNATSConsumerWithOpts(context.Background(), "test", tt.cfg, tt.opts...)
			if err != nil {
				t.Fatalf("NewNATSConsumerWithOpts() error = %v", err)
			}
			c := nc.(*consumer)
			defer c.cancel()
			if c.reliableDelivery != tt.want {
				t.Errorf("reliableDelivery = %v, want %v", c.reliableDelivery, tt.want)
			}
		})
	}
}
