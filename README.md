# MongoRPC

**MongoDB + gRPC = MongoRPC**

A high-performance gRPC proxy for MongoDB, enabling seamless database access from any platform.

[![Go Version](https://img.shields.io/badge/go-1.24+-00ADD8?style=flat&logo=go)](https://golang.org)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

## Features

- ✅ **Full MongoDB Type Support** - ObjectId, Decimal128, GeoPoint, UUID, Regex, and more
- ✅ **gRPC API** - High-performance, strongly-typed API with streaming support
- ✅ **Aggregation Pipelines** - Full MongoDB aggregation framework support
- ✅ **Transactions** - ACID transaction support
- ✅ **Change Streams** - Real-time data change notifications
- ✅ **API-Key Authentication** - Enabled with `--api-keys`
- ✅ **Security Rules** - Per-collection access rules written in CEL, enforced on every RPC; read rules are checked per document ([docs/rules.md](docs/rules.md))
- ✅ **MCP server for AI agents** - Built-in, stateless [Model Context Protocol](docs/mcp.md) endpoint (`--mcp`), gated by the same auth and rules, with OAuth 2.1 discovery so clients can sign users in through your identity provider
- ✅ **Resumable subscriptions** - `Watch` streams carry resume tokens and heartbeats, so clients reconnect without missing changes ([docs/watch.md](docs/watch.md))
- ✅ **Observability** - OpenTelemetry tracing, Prometheus metrics, health checks and rate limiting
- ✅ **Modern Go** - Built with Go 1.24+, mongo-driver v2, and structured logging

## Quick Start

### Prerequisites

- Go 1.24+
- MongoDB 6.0+
- [buf](https://buf.build) (for proto generation)

### Installation

```bash
# Clone the repository
git clone https://github.com/mongorpc/mongorpc.git
cd mongorpc

# Install dependencies
go mod download

# Build the server
go build -o bin/mongorpc ./cmd/server
```

### Running the Server

```bash
# Start MongoDB (if not running)
docker run -d -p 27017:27017 --name mongodb mongo:7.0

# Run MongoRPC server
./bin/mongorpc --address localhost:50051 --mongodb-uri mongodb://localhost:27017
```

### Running with Docker

Release images are published for `linux/amd64` and `linux/arm64`:

```bash
docker run -p 50051:50051 -p 9090:9090 \
  -e MONGODB_URI=mongodb://host.docker.internal:27017 \
  ghcr.io/mongorpc/mongorpc:1
```

Or build locally with `docker build -t mongorpc .`.

### Configuration

| Flag | Environment | Default | Description |
|------|-------------|---------|-------------|
| `--address` | `SERVER_ADDRESS` | `localhost:50051` | Listen address for gRPC, gRPC-Web and Connect |
| `--mongodb-uri` | `MONGODB_URI` | `mongodb://localhost:27017` | MongoDB connection URI |
| `--database` | `MONGODB_DATABASE` | `mongorpc` | Default database |
| `--debug` | `DEBUG` | `false` | Enable debug logging |
| `--cors-origins` | `CORS_ORIGINS` | (none) | Browser origins allowed to call the API (`*` for any); CORS is off when empty |
| `--watch-heartbeat` | `MONGORPC_WATCH_HEARTBEAT` | `10s` | How often an idle `Watch` stream sends its latest resume token (see [docs/watch.md](docs/watch.md)) |
| `--mcp` | `MONGORPC_MCP` | `false` | Serve an MCP endpoint for AI agents at `/mcp` (see [docs/mcp.md](docs/mcp.md)) |
| `--mcp-allow-writes` | `MONGORPC_MCP_ALLOW_WRITES` | `false` | Also expose the MCP insert, update and delete tools |
| `--oauth-issuer` | `MONGORPC_OAUTH_ISSUER` | (none) | Accept access tokens from this OAuth authorization server and advertise it to MCP clients (see [docs/mcp.md](docs/mcp.md#oauth)) |
| `--oauth-resource` | `MONGORPC_OAUTH_RESOURCE` | (none) | Public URL of the MCP endpoint. It is the audience tokens must carry, unless `--oauth-audience` names another |

### Protocols

One port serves three protocols, chosen per request by content type:

- **gRPC** over HTTP/2, with or without TLS (cleartext h2c), for Go, Dart, Swift and other gRPC clients.
- **gRPC-Web** for browser clients that already speak it.
- **Connect** over HTTP/1.1 or HTTP/2, with binary protobuf or JSON. This is what `@mongorpc/client` uses in browsers, Node, Deno, Bun and edge runtimes such as Cloudflare Workers and Vercel Edge.

Because Connect accepts plain JSON, any HTTP client can call the API:

```bash
curl -H 'Content-Type: application/json' \
  -d '{"database": "test"}' \
  http://localhost:50051/mongorpc.v1.MongoRPC/ListCollections
```

With `--mcp`, the same port also serves a [Model Context Protocol](docs/mcp.md) endpoint at `/mcp` so AI agents can query the database through the same authentication and security rules:

```bash
claude mcp add --transport http mongorpc http://localhost:50051/mcp --header "Authorization: Bearer $TOKEN"
```

The standard `grpc.health.v1.Health` service is served without authentication for load balancer and Kubernetes probes.

## Client Libraries

All SDKs are at v1.0.0 and target the `mongorpc.v1` API.

- **TypeScript/JavaScript**: [mongorpc-js](https://github.com/mongorpc/mongorpc-js) (`@mongorpc/client`)
- **Go**: [mongorpc-go](https://github.com/mongorpc/mongorpc-go)
- **Dart/Flutter**: [mongorpc-dart](https://github.com/mongorpc/mongorpc-dart) (`mongorpc_dart`)
- **Swift**: [mongorpc-swift](https://github.com/mongorpc/mongorpc-swift)

Runnable examples for every SDK live in [mongorpc/examples](https://github.com/mongorpc/examples).

### JavaScript Example

```typescript
import { MongoRPCClient } from '@mongorpc/client';

const client = new MongoRPCClient({ address: 'localhost:50051' });
const movies = client.db('sample_mflix').collection('movies');

const movie = await movies.findById('573a13b0f29313caabd35231');
```

### Dart Example

```dart
import 'package:mongorpc_dart/mongorpc_dart.dart';

final client = MongoRPC('localhost:50051');
final movies = client.database('sample_mflix').collection('movies');

final results = await movies.find({'year': {'\$gte': 2000}});
```

## Project Structure

```
mongorpc/
├── cmd/server/           # Server entry point
├── gen/                  # Generated protobuf/gRPC code
├── internal/
│   ├── api/mongorpc/    # gRPC service implementations
│   ├── config/          # Configuration management
│   ├── mcpserver/       # MCP endpoint for AI agents
│   ├── oauth/           # OAuth resource server (JWKS tokens, RFC 9728 metadata)
│   └── repository/      # Data access layer
│       └── mongodb/     # MongoDB client
├── proto/               # Protocol buffer definitions
│   └── mongorpc/v1/     # v1 API protos
├── buf.yaml             # Buf configuration
└── buf.gen.yaml         # Code generation config
```

## Development

### Generate Proto Code

```bash
buf generate proto
```

### Build

```bash
go build -o bin/mongorpc ./cmd/server
```

### Test with grpcurl

```bash
# List services
grpcurl -plaintext localhost:50051 list

# Create a document
grpcurl -plaintext -d '{
  "database": "test",
  "collection": "users",
  "document": {
    "fields": {
      "name": {"string_value": "Alice"},
      "age": {"int32_value": 30}
    }
  }
}' localhost:50051 mongorpc.v1.MongoRPC/CreateDocument
```

## API Overview

### Document Operations
- `GetDocument` - Get a single document by ID
- `ListDocuments` - List documents with filtering and pagination
- `CreateDocument` - Create a new document
- `UpdateDocument` - Update an existing document
- `DeleteDocument` - Delete a document
- `BatchGetDocuments` - Get multiple documents (streaming)

### Query Operations
- `RunQuery` - Execute queries with streaming results
- `Aggregate` - Run aggregation pipelines
- `CountDocuments` - Count matching documents
- `Distinct` - Get distinct field values

### Transaction Operations
- `BeginTransaction` - Start a new transaction
- `CommitTransaction` - Commit a transaction
- `AbortTransaction` - Abort a transaction

### Change Streams
- `Watch` - Watch collection for changes
- `WatchDatabase` - Watch database for changes

## License

Copyright 2021-2025 MongoRPC

Licensed under the Apache License, Version 2.0
