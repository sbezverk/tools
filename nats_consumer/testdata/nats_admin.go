// Command nats_admin provides small JetStream operations for the local testbed.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const defaultServerURL = "nats://127.0.0.1:4222"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return usageError()
	}

	serverURL := os.Getenv("NATS_URL")
	if serverURL == "" {
		serverURL = defaultServerURL
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := nats.Connect(serverURL, nats.Name("nats_consumer testdata helper"), nats.Timeout(5*time.Second))
	if err != nil {
		return fmt.Errorf("connect to %s: %w", serverURL, err)
	}
	defer conn.Close()

	js, err := conn.JetStream()
	if err != nil {
		return fmt.Errorf("initialize JetStream client: %w", err)
	}

	switch args[0] {
	case "create":
		if len(args) < 3 {
			return usageError()
		}
		stream := args[1]
		subjects := args[2:]
		_, err := js.AddStream(&nats.StreamConfig{
			Name:      stream,
			Subjects:  subjects,
			Storage:   nats.FileStorage,
			Retention: nats.LimitsPolicy,
			Replicas:  1,
		}, nats.Context(ctx))
		if err != nil {
			return fmt.Errorf("create stream %q: %w", stream, err)
		}
		fmt.Printf("Created stream %q with subjects: %s\n", stream, strings.Join(subjects, ", "))
		return nil

	case "publish":
		if len(args) < 2 {
			return usageError()
		}
		subject := args[1]
		var payload []byte
		switch {
		case len(args) == 2:
			payload = []byte("hello from nats_consumer testdata")
		case len(args) == 3 && args[2] == "-":
			payload, err = io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("read message from stdin: %w", err)
			}
		default:
			payload = []byte(strings.Join(args[2:], " "))
		}
		ack, err := js.Publish(subject, payload, nats.Context(ctx))
		if err != nil {
			return fmt.Errorf("publish to %q: %w", subject, err)
		}
		fmt.Printf("Published to %q (stream %q, sequence %d)\n", subject, ack.Stream, ack.Sequence)
		return nil

	case "delete":
		if len(args) != 2 {
			return usageError()
		}
		if err := js.DeleteStream(args[1], nats.Context(ctx)); err != nil {
			return fmt.Errorf("delete stream %q: %w", args[1], err)
		}
		fmt.Printf("Deleted stream %q\n", args[1])
		return nil

	case "delete-consumer":
		if len(args) != 3 {
			return usageError()
		}
		stream, consumer := args[1], args[2]
		if err := js.DeleteConsumer(stream, consumer, nats.Context(ctx)); err != nil {
			return fmt.Errorf("delete consumer %q from stream %q: %w", consumer, stream, err)
		}
		fmt.Printf("Deleted consumer %q from stream %q\n", consumer, stream)
		return nil

	default:
		return usageError()
	}
}

func usageError() error {
	return fmt.Errorf("usage: nats_admin.go create STREAM SUBJECT... | publish SUBJECT [MESSAGE...] | delete STREAM | delete-consumer STREAM DURABLE_CONSUMER")
}
