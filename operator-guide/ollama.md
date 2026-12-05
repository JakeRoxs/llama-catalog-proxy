# Ollama setup

[Operator guide](../OPERATOR-GUIDE.md)

## Ollama

[Ollama](https://ollama.com) exposes OpenAI-compatible endpoints and works as a backend without
translation. Point its health path at the liveness endpoint:

```yaml
default_backend: ollama
backends:
  ollama:
    url: http://ollama-host:11434
    health_path: /api/version
    prefix: ""
```

With a prefix such as `ollama/`, models appear as `ollama/qwen3:8b` in the aggregated catalog.
Both OpenAI-compatible requests and native `POST /api/chat`, `/api/generate`, and `/api/embed`
requests route by their top-level `model` and have the prefix stripped before reaching Ollama.
The client may send any API key, including the placeholder `ollama`; credentials are forwarded as
given and local Ollama ignores them.

### Ollama catalog enrichment

Set `ollama_show_enrichment: true` to fetch each model's native details via `POST /api/show`
during catalog refresh and merge them under an `ollama` key on the model object:

```yaml
backends:
  ollama:
    url: http://ollama-host:11434
    health_path: /api/version
    prefix: ollama/
    ollama_show_enrichment: true
```

```json
{
  "id": "ollama/qwen3:8b",
  "object": "model",
  "owned_by": "library",
  "ollama": {
    "context_length": 40960,
    "max_completion_tokens": 8192,
    "parameter_size": "8.3B",
    "quantization_level": "Q4_K_M",
    "family": "qwen3",
    "format": "safetensors",
    "capabilities": ["completion", "toolcalling"]
  }
}
```

Fields are included only when Ollama reports them. `context_length` is taken from
`details.context_length`, falling back to `model_info[<architecture>.context_length]`. Requests
run with bounded concurrency (8 parallel), so a 10-model Ollama with 50ms per `/api/show` adds
about 100ms to a catalog refresh instead of 500ms sequential. A failing `/api/show` for one model
omits its metadata without failing the catalog. Enrichment is off by default.

Ollama implements a subset of OpenAI request fields. The proxy forwards those fields unchanged;
check the backend version's documentation for request compatibility.
