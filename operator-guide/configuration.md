# Proxy configuration

[Operator guide](../OPERATOR-GUIDE.md)

- [Example configuration](#configuration)
- [Environment overrides, timeouts, and path routing](#configuration-reference)
- [Hot reload and restart rules](#configuration-hot-reload)

## Configuration

The default configuration path is `/config/config.yaml`. Override it with `--config`.

```yaml
listen: 0.0.0.0:8080
log_level: INFO

default_backend: default
backends:
  default:
    url: http://openai-backend-default:8080
    prefix: ""
    # api_key: replace-with-default-api-key
  gpu:
    url: http://openai-backend-gpu:8080
    prefix: gpu/
    # api_key: replace-with-gpu-api-key
    # health_path: /api/version
    # headers:
    #   X-Custom-Backend-Header: value

path_routes:
  /comfyui: gpu

# Wait for active ComfyUI queue jobs before forwarding inference requests to
# the same backend endpoint. Requires path_routes /comfyui. Timeout returns HTTP 504.
# comfyui_wait_timeout: 45m

models_cache_ttl: 5m
request_timeout: 10s
# health_timeout: 2s   # inherits request_timeout when omitted
# catalog_timeout: 20s # inherits request_timeout when omitted
max_json_request_body_bytes: 67108864
```

The named default backend must exist and may use an empty or configured public prefix. Non-empty
routing prefixes must be unique. Model IDs without a matching prefix still route to the default
backend. Backend URLs must be absolute HTTP or HTTPS URLs. Optional `api_key` values inject
`Authorization` and `X-Api-Key` only when the client did not provide credentials. Optional backend
headers are also applied only when the request does not already contain that header. Optional
`health_path` values must be canonical absolute paths without a query or fragment; they default to
`/health` and control the readiness probe target only. Optional `ollama_show_enrichment` enables
[Ollama `POST /api/show` catalog enrichment](ollama.md#ollama-catalog-enrichment).
Header values, API keys, and request bodies are not logged.

## Configuration reference

`max_json_request_body_bytes` limits uncompressed JSON bodies that must be buffered for model-aware
routing. Oversized JSON requests return `413 Request Entity Too Large`. Explicitly non-JSON,
compressed, and path-routed request bodies remain streaming passthroughs when peer routing is
disabled; see [peer routing and request limits](federation.md#peer-routing-and-request-limits)
for its inspection and media-type restrictions.

Environment overrides:

| Variable                                | Meaning                              |
| --------------------------------------- | ------------------------------------ |
| `LLAMA_CATALOG_LISTEN`                  | HTTP listen address                  |
| `LLAMA_CATALOG_DEFAULT_BACKEND_URL`     | URL of the named default backend     |
| `LLAMA_CATALOG_DEFAULT_BACKEND_API_KEY` | API key of the named default backend |
| `LLAMA_CATALOG_MODELS_CACHE_TTL`        | Per-backend catalog cache duration   |
| `LLAMA_CATALOG_REQUEST_TIMEOUT`         | Fallback for health/catalog budgets; also sets HTTP `ReadHeaderTimeout` |
| `LLAMA_CATALOG_HEALTH_TIMEOUT`          | Readiness health-check budget        |
| `LLAMA_CATALOG_CATALOG_TIMEOUT`         | Backend catalog refresh budget       |
| `LLAMA_CATALOG_LOG_LEVEL`               | `debug`, `info`, `warn`, or `error`  |

Backend definitions remain in YAML so model namespaces and routing destinations stay explicit.

`request_timeout` is the compatibility fallback for health/catalog operation budgets and also
sets the HTTP server's `ReadHeaderTimeout` at startup. It is not an inference wall-clock deadline: proxied
generation, SSE flushing, and WebSocket lifetimes are not bounded by it. When `health_timeout` or
`catalog_timeout` are omitted, they inherit `request_timeout`, preserving existing configurations.
Set `health_timeout` short so an offline homelab backend does not delay readiness, and set
`catalog_timeout` long enough for catalog discovery plus optional Ollama `/api/show` enrichment.

`path_routes` sends requests to a backend by URL path before request-body model routing. Paths must
be canonical absolute paths without a trailing slash. A route matches its exact path and
slash-delimited descendants; overlapping routes use the longest match. Local `GET /v1/models`,
`/health`, and `/ready` handlers take precedence. Path-route changes participate in configuration
hot reload.

## Configuration hot reload

The proxy hashes the config file every 2 seconds and applies content changes without a container
restart, including same-size edits whose modification timestamp did not change.

- Backend URLs, prefixes, API keys, headers, and health paths take effect on the next request.
- `log_level` changes take effect immediately.
- If a new config fails to validate, the running configuration is kept and an error is logged; a
  corrected file is picked up automatically on the next poll.
- Changing the `listen` address is not applied at runtime and is logged as requiring a restart.
- The per-backend catalog cache is rebuilt on reload. The default TTL is five minutes.

For hot reload to work with Docker bind mounts, mount the config's **directory** rather than the
file. A single-file bind mount can capture the file's inode at container start, so replacing the
file (e.g. with `sed -i`) leaves the container reading a stale copy. Mounting the directory makes
the container look up `config.yaml` by name on each access:

```yaml
volumes:
  - ./config-dir/:/config:ro
```
