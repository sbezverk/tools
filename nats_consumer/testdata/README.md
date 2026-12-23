# NATS command line test helpers

These scripts use the Go NATS client dependency already used by this project,
so the separate NATS CLI is not required. They need the Go toolchain and the
project's Go dependencies. By default they connect to the testbed server at
`nats://127.0.0.1:4222`. Set `NATS_URL` to use another server.

```sh
./create_stream.sh ROUTES 'bmp.route.*.ipv4' 'bmp.route.*.ipv6'
./publish_message.sh bmp.route.peer1.ipv4
./publish_message.sh bmp.route.peer1.ipv4 '{"prefix":"192.0.2.0/24"}'
./delete_consumer.sh ROUTES route-processor
./delete_stream.sh ROUTES
```

NATS calls message destinations **subjects**. A stream captures messages whose
subjects match its configured filters. The publish script uses JetStream mode
so it reports a publish acknowledgment; the destination subject must match a
stream configured on the server. Deleting a stream also deletes its stored
messages and server-side consumers.

Use `delete_consumer.sh` when you only want to remove one durable consumer and
keep the stream and its messages.

You can publish message content from standard input by passing `-` as the
message argument:

```sh
cat route.json | ./publish_message.sh bmp.route.peer1.ipv4 -
```
