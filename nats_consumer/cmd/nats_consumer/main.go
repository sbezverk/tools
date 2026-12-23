package main

import (
	"context"
	"flag"
	"os"
	"os/signal"

	"github.com/golang/glog"
	"github.com/sbezverk/tools/nats_consumer"
)

func main() {
	flag.Parse()
	_ = flag.Set("logtostderr", "true")

	ctx := context.Background()
	cfg := &nats_consumer.NATSConsumerConfig{
		Servers:          []string{"nats://localhost:4222"},
		Stream:           "gobmp",
		Topics:           []string{"topic1", "topic2", "topic3"},
		Durable:          "gobmp-consumer",
		ReliableDelivery: false,
	}
	consumer, err := nats_consumer.NewNATSConsumer(ctx, "example-consumer", cfg)
	if err != nil {
		glog.Errorf("Failed to create NATS consumer: %v", err)
		os.Exit(1)
	}
	if err := consumer.Start(); err != nil {
		glog.Errorf("Failed to start NATS consumer: %v", err)
		os.Exit(1)
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)

	ctx, cancel := context.WithCancel(ctx)
	topics := consumer.GetTopics()
	for _, topic := range topics {
		go processMsg(ctx, topic)
	}

	// Block until a signal is received.
	s := <-c
	glog.Infof("Got signal: %v", s)

	cancel()
	consumer.Stop()
}

func processMsg(ctx context.Context, topic nats_consumer.TopicDescr) {
	glog.Infof("Started processing messages for topic: %s", topic.Name)
	for {
		select {
		case msgs, ok := <-topic.BatchChannel:
			if !ok {
				// The consumer closes the channel when the topic stops, either
				// on Stop or after an unrecoverable fetch error. Check the
				// stats and logs to find out why.
				glog.Warningf("Batch channel for topic %s is closed, stopping", topic.Name)
				return
			}
			for _, msg := range msgs {
				// Process each message here.
				// For example, just log it.
				glog.Infof("Received message on topic %s: %+v", topic.Name, msg)
			}
		case <-ctx.Done():
			return
		}
	}
}
