package nats_consumer

import (
	"crypto/tls"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/golang/glog"
	nats "github.com/nats-io/nats.go"
)

type NATSConsumerOption func(*natsConsumerOptions) error

func applyNATSConsumerOptions(opts ...NATSConsumerOption) (*natsConsumerOptions, error) {
	options := &natsConsumerOptions{}
	for _, opt := range opts {
		if err := opt(options); err != nil {
			return nil, err
		}
	}
	return options, nil
}

func WithMaxMessageAge(age time.Duration) NATSConsumerOption {
	return func(o *natsConsumerOptions) error {
		o.maxMessageAge = age
		return nil
	}
}

func WithReliableDelivery(enabled bool) NATSConsumerOption {
	return func(o *natsConsumerOptions) error {
		o.reliableDelivery = enabled
		return nil
	}
}

func WithTLSConfig(config *tls.Config) NATSConsumerOption {
	return func(o *natsConsumerOptions) error {
		o.tlsConfig = config.Clone()
		return nil
	}
}

func setupCallbacks(consumer *consumer, opts *nats.Options) *nats.Options {
	// cancel := consumer.cancel
	//connState := &consumer.connectionState
	opts.ConnectedCB = func(nc *nats.Conn) {
		consumer.consumerStats.natsConnectedTotal.Add(1)
		//connState.Store(connected)
		select {
		case consumer.connectionState <- connected:
		case <-consumer.ctx.Done():
		}
		glog.Infof("NATS connected to %s", nc.ConnectedAddr())
	}

	opts.DisconnectedErrCB = func(nc *nats.Conn, err error) {
		consumer.consumerStats.natsDisconnectedTotal.Add(1)
		//consumer.setConnectionStateUnlessStopping(reconnecting)
		select {
		case consumer.connectionState <- reconnecting:
		case <-consumer.ctx.Done():
		}
		glog.Infof("NATS disconnected: %v", err)
	}

	opts.ReconnectErrCB = func(nc *nats.Conn, err error) {
		consumer.consumerStats.natsReconnectErrorsTotal.Add(1)
		//connState.Store(reconnecting)
		select {
		case consumer.connectionState <- reconnecting:
		case <-consumer.ctx.Done():
		}
		glog.Infof("NATS reconnect attempt failed: %v", err)
	}

	opts.ReconnectedCB = func(nc *nats.Conn) {
		consumer.consumerStats.natsReconnectedTotal.Add(1)
		select {
		case consumer.connectionState <- connected:
		case <-consumer.ctx.Done():
		}
		glog.Infof("NATS reconnected to %s", nc.ConnectedAddr())
	}

	opts.ClosedCB = func(nc *nats.Conn) {
		consumer.consumerStats.natsClosedTotal.Add(1)
		// connState.Store(closed)
		select {
		case consumer.connectionState <- closed:
		case <-consumer.ctx.Done():
		}
		glog.Infof("NATS permanently closed: %v", nc.LastError())
		// Notify the application supervisor.
		consumer.cancel()
	}

	opts.AsyncErrorCB = func(
		nc *nats.Conn,
		sub *nats.Subscription,
		err error,
	) {
		switch {
		case errors.Is(err, nats.ErrSlowConsumer):
			consumer.consumerStats.natsSlowConsumerTotal.Add(1)
			glog.Infof("NATS slow consumer detected")

		case errors.Is(err, nats.ErrPermissionViolation):
			consumer.consumerStats.natsPermissionViolations.Add(1)
			glog.Infof("NATS permission violation: %v", err)
			// cancel()

		default:
			consumer.consumerStats.natsAsyncErrorsTotal.Add(1)
			glog.Infof("NATS asynchronous error: %v", err)
		}
	}

	opts.DiscoveredServersCB = func(nc *nats.Conn) {
		glog.Infof("NATS discovered servers: %v", nc.DiscoveredServers())
	}

	opts.LameDuckModeHandler = func(nc *nats.Conn) {
		consumer.consumerStats.natsLameDuckTotal.Add(1)
		glog.Infof("NATS server is preparing to shut down")
	}

	opts.PingInterval = 15 * time.Second
	opts.MaxPingsOut = 2

	opts.CustomReconnectDelayCB = reconnectDelay

	return opts
}

func reconnectDelay(attempts int) time.Duration {
	delay := time.Second

	for i := 1; i < attempts && delay < 30*time.Second; i++ {
		delay = min(delay*2, 30*time.Second)
	}

	// Add jitter by choosing a delay in the upper half
	// of the current backoff interval.
	return delay/2 + rand.N(delay/2)
}
