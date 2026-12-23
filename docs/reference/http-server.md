# HTTP Server Configuration

The Loom HTTP server provides REST API access (via gRPC-gateway), Server-Sent Events (SSE) streaming, CORS support, and Swagger UI documentation.

**Version**: v1.3.0

## Feature Status

- ✅ HTTP/REST gateway for LoomService (via grpc-gateway)
- ✅ SSE streaming for `/v1/weave:stream`
- ✅ CORS middleware with configurable origins, methods, headers
- ✅ Swagger UI served from CDN
- ✅ OpenAPI spec served from `gen/openapiv2/loom/v1/loom.swagger.json`
- ✅ Apps browser (`/apps/`) when AppHTMLProvider is configured
- ✅ Simple health check (`/health`) and detailed health check (`/v1/health`)
- ⚠️ OpenAPI spec is read from disk at runtime (requires `gen/openapiv2/` directory to be present alongside the binary)

## Quick Start

Start the server with HTTP endpoints enabled:

```bash
# Default HTTP port: 5006
looms serve --http-port 5006

# Disable HTTP (gRPC only)
looms serve --http-port 0
```

## HTTP or HTTPS

The HTTP port follows `server.tls.enabled`:

| `server.tls.enabled` | The HTTP port serves | Base URL |
|---|---|---|
| `false` (default) | Plain HTTP | `http://<host>:<http_port>` |
| `true` | HTTPS only, with the certificate the gRPC port presents. A plain-HTTP request gets `400 Bad Request` (`Client sent an HTTP request to an HTTPS server.`) and reaches no route. | `https://<host>:<http_port>` |

The examples on this page use `http://localhost:5006`; on a TLS-enabled server use `https://` (and `curl --cacert <ca file>`, or `-k` for a self-signed development certificate). A health probe on a TLS-enabled server needs HTTPS too (Kubernetes: `scheme: HTTPS` on the `httpGet` probe). See [TLS Configuration](./tls.md).

**Changed in**: Unreleased (after v1.4.0). In v1.4.0 and earlier the HTTP port served plain HTTP even with TLS enabled, and the gateway routes answered `503` on such a server.

The gateway routes reach the service over an in-memory gRPC connection inside the server process, with the interceptor chain of the gRPC port. They do not connect to the gRPC port, so they work whether or not it requires TLS.

Embedders: `HTTPServer.SetTLSConfig` makes an `HTTPServer` serve HTTPS, `HTTPServer.UseInProcessGateway(server.StartInProcessGRPC(register, serverOptions...))` gives its gateway the in-memory connection (without it the gateway dials the gRPC address with no transport security), and `HTTPServer.Serve(ctx, listener)` serves on a listener you choose (`HTTPServer.Listen` opens the one for the server's address; `Start` is `Listen` then `Serve`). `Serve` refuses a TLS configuration that names no certificate. `Stop` shuts the HTTP server down, then closes the gateway's connection to the gRPC server, then stops the in-memory gRPC server.

What `net/http` itself reports on the port (a failed TLS handshake, a panic in a handler, an accept error) is written to the server's log at Warn by the logger `net/http`.

## Endpoints

### Core Endpoints

- **Simple Health Check**: `GET /health` -- returns `{"status":"healthy"}` (static, always 200 if server is running)
- **gRPC Health Check**: `GET /v1/health` -- returns `HealthStatus` proto with per-component status, version, and uptime (via gRPC-gateway)
- **Swagger UI**: `GET /swagger-ui`
- **OpenAPI Spec**: `GET /openapi.json`
- **SSE Streaming**: `POST /v1/weave:stream`

### API Endpoints

LoomService gRPC endpoints are available via HTTP/REST through the grpc-gateway. Only LoomService is registered with the HTTP gateway (other gRPC services like ToolRegistryService are gRPC-only). Example endpoints:

- `POST /v1/weave` - Execute agent query
- `POST /v1/sessions` - Create session
- `GET /v1/sessions` - List sessions (paginated, with optional filters)
- `GET /v1/sessions/{session_id}` - Get session
- `DELETE /v1/sessions/{session_id}` - Delete session
- `POST /v1/weave:stream` - Stream agent execution (SSE)

This is a subset; LoomService exposes 38 HTTP path patterns via gRPC-gateway. See `/swagger-ui` for the full LoomService API. (The generated OpenAPI spec is built from all annotated protos, so `/swagger-ui` also lists endpoints for services such as TaskService and SkillsImportService that are *not* HTTP-registered and are reachable over gRPC only.)

#### List sessions (`GET /v1/sessions`)

Query parameters (all optional):

| Parameter | Description |
|-----------|-------------|
| `state` | Filter by session `state` |
| `backend` | Filter by `backend` |
| `offset` | Number of matching sessions to skip (default: 0) |
| `limit` | Page size; omitted or `<= 0` defaults to **50**; values above **500** are capped at **500** |
| `agent_id` | Filter by session agent id (often the configured agent name) |
| `project_id` | Filter by `metadata.project_id` (from session context or artifact metadata) |
| `metadata_status` | Filter by artifact metadata lifecycle (e.g. `active`, `completed`) |

The response includes `sessions` for the current page and `total_count`: the number of sessions **matching the filters before** `offset`/`limit`, converted with `types.SafeInt32` in the server so values above `math.MaxInt32` saturate at `2147483647` instead of wrapping. Session payloads include in-memory attribution (`agent_id`, `agent_name`, `started_at`, context-backed `metadata`, and `backend`). When `artifacts.session_metadata_enabled` is **true** (env `LOOM_ARTIFACTS_SESSION_METADATA_ENABLED=1`), fields that come from `metadata.json` (`ended_at`, `artifact_count`, lifecycle `metadata_status`) are merged when you filter by `metadata_status` or `project_id` (so filtering stays correct). With the flag off (default), list responses do not read `metadata.json` per session and `metadata_status` is left unset unless supplied elsewhere. For a single session, `GET /v1/sessions/{session_id}` merges on-disk metadata when the flag is enabled. See [session artifact metadata](../architecture/artifacts.md#session-artifact-metadata-metadatajson).

> [!NOTE]
> `CreateSessionRequest.agent_id` (optional) selects which agent handles the new session. That is distinct from `Session.agent_id` on each listed session, which identifies the agent that owns that conversation.

### Apps Browser

- **Apps UI**: `GET /apps/` - Browse and interact with Loom apps (available when an app HTML provider is configured)

The `/apps/` endpoint serves the HTML UI for Loom apps. Requests to `/apps` (without trailing slash) are redirected to `/apps/`.

**Changed in**: Unreleased (after v1.4.0). Earlier versions served `/apps/` and `/apps/<name>` to any caller.

`/apps/` and `/apps/<name>` are served in-process, so `looms serve` runs the gRPC unary interceptors on them itself, as it does for the `ListUIApps` and `GetUIApp` RPCs:

| Server setting | `/apps/` and `/apps/<name>` |
|----------------|------------------------------|
| `server.auth.enabled: true`, `server.auth.mode: required` (the default mode) | `401 Unauthorized` without a valid `Authorization: Bearer <jwt>` header. A request that is not admitted gets `401` whatever the app name, so it cannot tell a valid name from an invalid or unknown one. |
| `server.auth.enabled: true`, `server.auth.mode: optional` | A request with no token is served, as the gRPC server serves it in this mode: the rows for auth disabled apply. A token that is present but invalid gets `401`. **Optional mode does not protect app pages.** |
| Auth disabled, PostgreSQL storage with `storage.postgres.require_user_id: true` | `401 Unauthorized` without a `Grpc-Metadata-X-User-Id` header. |
| Auth disabled otherwise | Open, as before. |

A `Grpc-Metadata-X-User-Id` value that is longer than 256 characters or contains a control character is refused with `400 Bad Request`, as on every other route.

A browser does not add an `Authorization` header when it navigates to a page. With auth required, open an app page through a proxy that adds the header, or fetch the HTML with a script that sends it. There is no cookie or query-parameter sign-in for `/apps/`.

This applies to the TUI: its `/apps` command lists the apps over gRPC, with the TUI's own credentials, and then opens `http://<http address>/apps/<name>` in the browser (`https://` when the server reports TLS enabled). On a server with auth required the list still works, and the page the browser opens is the `401` response (`authorization bearer token required`) unless a proxy in front of the HTTP port adds the header. The TUI does not detect this and still reports `Opened <name> in browser` ([#811](https://github.com/teradata-labs/loom/issues/811)).

### Routes that are not authenticated

`/health`, `/swagger-ui`, `/openapi.json` and the redirect from `/apps` to `/apps/` serve fixed content and never require credentials. Every other route requires what the gRPC server requires for the same call, in the same auth mode.

### Request Body Limit

**Added in**: Unreleased (after v1.4.0). Earlier versions read a request body of any size.

The server reads at most 16 MiB (16,777,216 bytes) of a request body on every route. A larger body is refused: `/v1/weave:stream` answers `413 Request Entity Too Large` and starts no stream; a gateway route answers `400 Bad Request` (`request body too large`) without calling the gRPC server. The limit is not configurable.

The limit is four times the 4 MiB the gRPC server accepts for one message, because a JSON body is larger than the message it encodes:

| Content | Size in JSON | Effect |
|---------|--------------|--------|
| A `bytes` field, such as the `content` of `POST /v1/artifacts` | Base64: four thirds of its size | An upload of up to about 4 MiB of content works over HTTP as it does over gRPC. |
| Non-ASCII text written as `\u` escapes (the default of Python's `json` module) | Up to three times its UTF-8 size | Accepted whenever the message fits the gRPC limit. |
| ASCII or control characters written as `\u` escapes (six bytes each; Go's `encoding/json` writes `<`, `>` and `&` this way), or whitespace between tokens | Up to six times, or more with whitespace | A body like this can be over 16 MiB while its message is under 4 MiB. It is refused over HTTP; the same message is accepted over gRPC. |

A gateway request whose body is under 16 MiB and whose message is over 4 MiB is refused by the gRPC server: `429 Too Many Requests` (`received message larger than max`), as before.

`/v1/weave:stream` reads its body only after the request is admitted, so a request without the credentials the server requires is refused without its body being read.

### Refused Requests in the Server Log

A request that `/v1/weave:stream` or an `/apps` route refuses before it serves anything (a malformed `Grpc-Timeout` header, no valid credentials, a body that does not decode, a body over the limit) writes one log line at Info level:

| Field | Value |
|-------|-------|
| message | `HTTP request refused` |
| `grpc_method` | The RPC the route stands in for, for example `/loom.v1.LoomService/StreamWeave` |
| `path` | The request path |
| `grpc_code` | The gRPC status code, for example `Unauthenticated` |
| `http_status` | The HTTP status sent |
| `remote_addr` | The caller's address as the server sees it (the proxy's address behind a proxy) |

The line never contains the token or any other header value. A gateway route is refused either by the gateway in this process (a body over the limit, a body that does not decode, a malformed `Grpc-Timeout`) or by the gRPC server (missing or invalid credentials). Neither writes this line.

## CORS Configuration

### Development (Default)

By default, CORS is permissive for developer experience:

```yaml
server:
  http_port: 5006
  cors:
    enabled: true
    allowed_origins: ["*"]  # ⚠️ INSECURE for production!
    allowed_methods: ["GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"]
    allowed_headers: ["*"]
    exposed_headers: ["Content-Length", "Content-Type"]
    allow_credentials: false
    max_age: 86400  # 24 hours
```

**⚠️ Security Warning**: Wildcard origins allow any website to access your API. The server logs a warning on startup.

### Production Configuration

For production deployments, **always specify allowed origins**:

```yaml
server:
  http_port: 5006
  cors:
    enabled: true
    # ✅ Specify exact domains
    allowed_origins:
      - "https://yourdomain.com"
      - "https://app.yourdomain.com"
      - "https://www.yourdomain.com"

    # ✅ Restrict methods to what's needed
    allowed_methods:
      - "GET"
      - "POST"
      - "PUT"
      - "DELETE"
      - "OPTIONS"

    # ✅ Specify required headers only
    allowed_headers:
      - "Content-Type"
      - "Authorization"
      - "X-Request-ID"

    exposed_headers:
      - "Content-Length"
      - "Content-Type"
      - "X-Request-ID"

    # ✅ Enable credentials for authenticated APIs
    allow_credentials: true

    max_age: 86400
```

**Example config**: [`examples/config/looms-production-cors.yaml`](../../examples/config/looms-production-cors.yaml)

### CORS Options

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `enabled` | bool | `true` | Enable/disable CORS |
| `allowed_origins` | []string | `["*"]` | Allowed origin domains (wildcard or specific) |
| `allowed_methods` | []string | `["GET", "POST", ...]` | Allowed HTTP methods |
| `allowed_headers` | []string | `["*"]` | Allowed request headers. A list that contains `*` is sent as `*, Authorization`: in the Fetch standard `*` does not cover the `Authorization` header, so a browser that follows it refuses a cross-origin bearer token otherwise (Chrome 159 accepts it under `*` alone; other browsers were not tested). A list without `*` is sent as configured, so name `Authorization` in it when clients sign in. |
| `exposed_headers` | []string | `["Content-Length", ...]` | Headers exposed to browser |
| `allow_credentials` | bool | `false` | Allow credentials (cookies, auth headers) |
| `max_age` | int | `86400` | Preflight cache duration (seconds) |

### Security Validations

The server enforces security rules:

1. **Wildcard + Credentials Blocked**: Cannot use `allowed_origins: ["*"]` with `allow_credentials: true` (browsers reject this)
2. **Startup Warnings**: Wildcard origins trigger warnings in logs

### Environment Variables

Override CORS settings via environment variables. Loom uses the `LOOM_` prefix with underscores replacing dots in config keys:

```bash
# Override specific CORS settings via environment
export LOOM_SERVER_CORS_ENABLED=true
export LOOM_SERVER_CORS_ALLOW_CREDENTIALS=false

# Or specify a config file via CLI flag
looms serve --config /path/to/config.yaml

# Default config file location: $LOOM_DATA_DIR/looms.yaml
```

## Swagger UI

### Accessing Documentation

Open your browser to:
```
http://localhost:5006/swagger-ui
```

The Swagger UI provides:
- Interactive API documentation
- Request/response schemas
- "Try it out" functionality
- Complete endpoint listing

### OpenAPI Specification

The raw OpenAPI spec is available at:
```
http://localhost:5006/openapi.json
```

Use this URL for:
- API client generation
- Postman/Insomnia imports
- Contract testing
- Documentation tools

### CDN-Based UI

Swagger UI is loaded from CDN (no bundling required):
- Zero impact on binary size
- Always up-to-date UI
- Requires internet connectivity to load assets

## Testing

### Simple Health Check

```bash
curl http://localhost:5006/health
```

Response:
```json
{"status":"healthy"}
```

### Detailed Health Check (via gRPC-gateway)

```bash
curl http://localhost:5006/v1/health
```

Response (example):
```json
{
  "status": "healthy",
  "components": {
    "llm.default": { "status": "healthy", "latencyMs": "142" }
  },
  "version": "1.3.0",
  "uptimeSeconds": "3600"
}
```

### CORS Preflight

```bash
curl -X OPTIONS http://localhost:5006/v1/weave \
  -H "Origin: https://example.com" \
  -H "Access-Control-Request-Method: POST" \
  -v
```

Expected headers:
```
Access-Control-Allow-Origin: *
Access-Control-Allow-Methods: GET, POST, PUT, DELETE, OPTIONS, PATCH
Access-Control-Allow-Headers: *
Access-Control-Max-Age: 86400
```

### API Call with CORS

```bash
curl -X POST http://localhost:5006/v1/sessions \
  -H "Origin: https://myapp.com" \
  -H "Content-Type: application/json" \
  -d '{}' \
  -v
```

CORS headers will be present in response.

### SSE Authentication and Identity

**Changed in**: Unreleased (after v1.4.0). Earlier versions ran `/v1/weave:stream` without authentication or user identity.

`/v1/weave:stream` calls the service in-process, so `looms serve` runs the gRPC stream interceptors on it itself. HTTP headers are mapped to gRPC metadata with the same rules as the gateway routes:

| Header | Effect |
|--------|--------|
| `Authorization: Bearer <jwt>` | Verified when `server.auth.enabled: true`; the token subject becomes the user. |
| `Grpc-Metadata-X-User-Id: <id>` | Legacy user identity when auth is disabled (as on gateway routes). |
| neither | SQLite storage: `default-user`. PostgreSQL storage: `storage.postgres.default_user_id`, or `401 Unauthorized` when `storage.postgres.require_user_id` is true. Always `401` when `server.auth.enabled` is true and `server.auth.mode` is `required` (the default mode). |
| `Grpc-Timeout: <n><unit>` | Sets the deadline of the turn, as on gateway routes (for example `30S`). When it passes, the stream ends with an error event (`"stage": "EXECUTION_STAGE_FAILED"`, `context deadline exceeded`). Without the header the HTTP server sets no deadline. |

With `server.auth.mode: optional`, a request with no token is not refused: it runs as the user the `Grpc-Metadata-X-User-Id` header names, or as the default user, exactly as with auth disabled. A token that is present but invalid is refused with `401` in both modes. Use `required` when every SSE turn must be authenticated.

A rejected request returns a plain HTTP error status before any SSE headers are written; the agent does not run, and the request body is not read. A body that does not decode as a `WeaveRequest` is `400 Bad Request` for an admitted caller.

`HTTPServer` applies these rules only when the embedding program installs the gRPC server's interceptors on it (`SetStreamInterceptors`, `SetUnaryInterceptors`), as `looms serve` does. A program that builds an `HTTPServer` and installs none serves `/v1/weave:stream` and `/apps` to every caller.

### SSE Streaming

```bash
curl -N -X POST http://localhost:5006/v1/weave:stream \
  -H "Content-Type: application/json" \
  -H "Origin: https://myapp.com" \
  -d '{"query":"test","session_id":""}' \
  -v
```

## Common Issues

### CORS Not Working

**Symptom**: Browser shows CORS errors despite configuration

**Solutions**:
1. Check server logs for CORS warnings
2. Verify `enabled: true` in config
3. Ensure origin matches exactly (including protocol and port)
4. Check browser console for specific error

### Preflight Failures

**Symptom**: OPTIONS requests fail with 404 or 405

**Solutions**:
1. Ensure CORS middleware is enabled
2. Check that `allowed_methods` includes `OPTIONS`
3. Verify server is listening on correct port

### Wildcard + Credentials Error

**Symptom**: Server exits immediately on startup with a fatal log message

**Cause**: Invalid combination of `allowed_origins: ["*"]` with `allow_credentials: true` (the server calls `logger.Fatal` which terminates the process)

**Solution**: Either:
- Use specific origins with credentials: `allowed_origins: ["https://app.com"]` + `allow_credentials: true`
- Or use wildcard without credentials: `allowed_origins: ["*"]` + `allow_credentials: false`

### Swagger UI Not Loading

**Symptom**: `/swagger-ui` page is blank or assets fail to load

**Solutions**:
1. Check `http_port` is configured (not 0); if 0, no HTTP server is started
2. Verify server started successfully (check logs for "Starting HTTP server")
3. Ensure CDN is accessible (Swagger UI CSS/JS are loaded from `cdn.jsdelivr.net`)

### OpenAPI Spec Not Found

**Symptom**: `/openapi.json` returns 404

**Cause**: The spec file is read from disk at `gen/openapiv2/loom/v1/loom.swagger.json` relative to the working directory

**Solution**: Run the server from the project root, or ensure the `gen/openapiv2/` directory is present in the working directory

## Integration Examples

### Frontend (React/Vue/Angular)

```javascript
// Configure API client with CORS
// Note: withCredentials requires the server's allowed_origins to list your
// exact origin (not "*") and allow_credentials: true. The default CORS config
// uses wildcard origins with allow_credentials: false, so omit withCredentials
// unless you have configured specific origins.
const api = axios.create({
  baseURL: 'http://localhost:5006',
  headers: {
    'Content-Type': 'application/json'
  }
});

// Call Loom API
const response = await api.post('/v1/weave', {
  query: 'Analyze sales data',
  session_id: sessionId
});
```

### SSE Streaming Client

The `/v1/weave:stream` endpoint requires `POST`, so the browser `EventSource` API (GET-only) cannot be used. Use `fetch()` with a `ReadableStream` instead:

```javascript
async function streamWeave(query, sessionId) {
  const response = await fetch('http://localhost:5006/v1/weave:stream', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ query, session_id: sessionId }),
  });

  const reader = response.body.getReader();
  const decoder = new TextDecoder();

  while (true) {
    const { done, value } = await reader.read();
    if (done) break;

    const chunk = decoder.decode(value, { stream: true });
    // Each SSE event is separated by a blank line
    for (const line of chunk.split('\n')) {
      if (line.startsWith('data: ')) {
        const progress = JSON.parse(line.slice(6));
        console.log('Progress:', progress);
      }
    }
  }
}

streamWeave('test', '');
```

## Performance

### Caching

- Preflight responses cached for 24 hours (configurable via `max_age`)
- Reduces OPTIONS requests from browsers
- Improves latency for cross-origin requests

### Concurrency

- HTTP server handles concurrent requests via Go's `net/http` goroutine-per-request model
- SSE streaming supports multiple simultaneous connections
- No explicit connection limits (OS defaults apply)
- Server timeouts: `ReadTimeout=30s`, `WriteTimeout=0` (disabled for SSE), `IdleTimeout=120s`

## Security Best Practices

1. **Production Origins**: Always use specific domains in production
2. **HTTPS Only**: Use HTTPS in production (configure TLS)
3. **Credentials**: Only enable if authentication required
4. **Header Restrictions**: Limit `allowed_headers` to necessary headers
5. **Method Restrictions**: Only allow methods your API uses
6. **Regular Updates**: Keep Loom updated for security patches

## Related Documentation

- [TLS Configuration](./tls.md) - HTTPS setup
- [CLI Reference](./cli.md) - Command-line options
- [Production Configuration](../../examples/config/looms-production-cors.yaml) - Example config

## Troubleshooting

Enable debug logging for CORS issues:

```yaml
logging:
  level: "debug"
  format: "json"
```

Check logs for CORS middleware activity.
