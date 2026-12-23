# NATS consumer testbed

This Compose testbed starts a single NATS server with JetStream enabled and
persistent file storage. It is intended for local development and integration
testing; it has no authentication or TLS configured.

Start the server from this directory:

```sh
docker compose up -d
```

Connection addresses:

- From a process on the host: `nats://127.0.0.1:4222`
- From another service in this Compose project: `nats://nats:4222`
- Monitoring HTTP API from the host: `http://127.0.0.1:8222`

The host port mappings publish the client port (`4222`) and monitoring port
(`8222`) on the host interfaces. The NATS process also listens on those ports
inside the Compose network. If either host port is already in use, change the
left side of its mapping, for example `4223:4222`.

Useful commands:

```sh
docker compose logs -f nats
docker compose ps
curl -fsS http://127.0.0.1:8222/healthz
curl -fsS 'http://127.0.0.1:8222/jsz?streams=true&consumers=true'
docker compose down
```

`docker compose down` preserves the named JetStream data volume. To reset the
testbed and remove all stored messages and durable consumer state:

```sh
docker compose down -v
```

The server is configured with JetStream but does not pre-create a stream. A
test or application should create its stream and durable consumer with the
subjects and retention policy it needs. For goBMP interoperability, the
producer currently creates/updates a `goBMP` stream; see the design document
for retention and durable provisioning considerations.
