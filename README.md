# API Fallback Router

A tiny, fast Go server that exposes **one OpenAI-compatible endpoint** in front of many upstream providers (Groq, OpenRouter, Together, DeepInfra, OpenAI, or anything OpenAI-compatible).

When one upstream hits a rate limit or fails, it **automatically falls over to the next provider** — your client never sees the error.

The local URL and API key are **hardcoded**, so they never change. Set them in Codex / your app once and forget.

---

## Features

- **OpenAI-compatible** — drop-in for `chat/completions`, `completions`, `embeddings`, `models`, etc.
- **Automatic failover** on `429` / `5xx` / network errors (before any bytes are streamed).
- **Client picks the model** — router forwards whatever `"model"` field the client sends.
- **Priority + round-robin** — lower `priority` number tried first; ties are load-balanced.
- **Cooldown-aware** — honors `Retry-After`; failing providers are paused for `cooldown_seconds`.
- **Streaming (SSE) passthrough** for `stream: true`.
- **Hardcoded local key & fixed URL** — never changes across restarts.
- **Single-file Go binary** — everything in `main.go`.

---

## Files

```
API_Fallback_GO/
├── main.go          # entire server (config loader, router, proxy, main)
├── go.mod
├── providers.json   # your upstream providers + real API keys
├── test_router.py   # latency test script
└── README.md
```

That's it. No `data/` folder, no generated files.

---

## Requirements

- Go **1.22+**
- Python **3.9+** (only for `test_router.py`)

---

## The hardcoded local API key

The key your client sends to the router is a constant defined at the top of `main.go`:

```go
const LocalAPIKey = "sk-local-apirouter-fallback-2026-change-me"
```

**Change it if you want** (any string works — pick something long and random for a shared machine). Rebuild after editing.

`test_router.py` has the same constant near the top — keep them in sync if you change it.

---

## Quick start

### 1. Put your upstream keys in `providers.json`

```json
{
  "listen": "127.0.0.1:8787",
  "cooldown_seconds": 30,
  "request_timeout_seconds": 300,
  "log_requests": true,
  "providers": [
    {
      "name": "groq-primary",
      "base_url": "https://api.groq.com/openai/v1",
      "api_key": "gsk_YOUR_REAL_KEY",
      "models": [],
      "priority": 1
    },
    {
      "name": "groq-backup",
      "base_url": "https://api.groq.com/openai/v1",
      "api_key": "gsk_ANOTHER_KEY",
      "models": [],
      "priority": 2
    },
    {
      "name": "openrouter",
      "base_url": "https://openrouter.ai/api/v1",
      "api_key": "sk-or-YOUR_KEY",
      "models": [],
      "priority": 3
    }
  ]
}
```

**Config fields:**

| Field | What it does |
|---|---|
| `listen` | Bind address. `127.0.0.1:PORT` = local only, `0.0.0.0:PORT` = exposed on LAN. |
| `public_url` | Optional. Override the URL printed in the banner. |
| `cooldown_seconds` | Fallback pause after a rate-limit / failure (used if no `Retry-After`). |
| `request_timeout_seconds` | Max time per upstream request. |
| `log_requests` | Log every routed request. |
| `providers[].name` | Any label for logs / `/status`. |
| `providers[].base_url` | Upstream base URL, e.g. `https://api.groq.com/openai/v1`. |
| `providers[].api_key` | Real upstream API key. |
| `providers[].models` | Optional whitelist. **Leave `[]` to accept any model** — the client decides at request time. |
| `providers[].priority` | Lower = tried first. Ties are round-robined. |

### 2. Build & run

```bash
go build -o apirouter.exe
./apirouter.exe
```

Or one-shot:

```bash
go run .
```

Custom config path:

```bash
./apirouter.exe -config my-providers.json
```

You'll see:

```
============================================================
 API Fallback Router — OpenAI-compatible
------------------------------------------------------------
 Base URL : http://127.0.0.1:8787/v1
 API Key  : sk-local-apirouter-fallback-2026-change-me
 Providers loaded : 3
   - [prio 1] groq-primary  https://api.groq.com/openai/v1  models=*
   - [prio 2] groq-backup   https://api.groq.com/openai/v1  models=*
   - [prio 3] openrouter    https://openrouter.ai/api/v1    models=*
============================================================
 Use these in your Codex/OpenAI client:
   OPENAI_BASE_URL=http://127.0.0.1:8787/v1
   OPENAI_API_KEY=sk-local-apirouter-fallback-2026-change-me
============================================================
```

### 3. Point your client at it

Any OpenAI-compatible client.

**Codex CLI (bash):**
```bash
export OPENAI_BASE_URL=http://127.0.0.1:8787/v1
export OPENAI_API_KEY=sk-local-apirouter-fallback-2026-change-me
codex
```

**Codex CLI (Windows PowerShell):**
```powershell
$env:OPENAI_BASE_URL = "http://127.0.0.1:8787/v1"
$env:OPENAI_API_KEY  = "sk-local-apirouter-fallback-2026-change-me"
codex
```

**curl:**
```bash
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer sk-local-apirouter-fallback-2026-change-me" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "openai/gpt-oss-120b",
    "messages": [{"role":"user","content":"Hi"}]
  }'
```

**Python (`openai` SDK):**
```python
from openai import OpenAI
client = OpenAI(
    base_url="http://127.0.0.1:8787/v1",
    api_key="sk-local-apirouter-fallback-2026-change-me",
)
resp = client.chat.completions.create(
    model="openai/gpt-oss-120b",
    messages=[{"role": "user", "content": "Hello"}],
)
print(resp.choices[0].message.content)
```

**Node (`openai` SDK):**
```js
import OpenAI from "openai";
const client = new OpenAI({
  baseURL: "http://127.0.0.1:8787/v1",
  apiKey: "sk-local-apirouter-fallback-2026-change-me",
});
const r = await client.chat.completions.create({
  model: "openai/gpt-oss-120b",
  messages: [{ role: "user", content: "Hi" }],
});
```

---

## Stopping the server

- **Foreground:** press `Ctrl+C`.
- **Background / stuck (Windows PowerShell):**
  ```powershell
  Get-Process apirouter | Stop-Process -Force
  ```

---

## Testing latency with `test_router.py`

```bash
pip install requests
python test_router.py
```

Hits `openai/gpt-oss-120b` by default and prints:
- blocking round-trip time + token usage,
- streaming **TTFT** (time-to-first-token), total time, chunk count, approx tokens/sec,
- which upstream served each request (`X-Router-Provider` header).

Options:

```bash
python test_router.py --prompt "explain quantum tunneling in 2 sentences"
python test_router.py --runs 5              # repeat 5 times
python test_router.py --skip-blocking       # streaming only
python test_router.py --base-url http://127.0.0.1:8787/v1 --key sk-local-...
```

Example output:

```
[blocking]   status=200  provider=groq-primary  time=  459.4 ms
             tokens: prompt=85 completion=82 total=167
             reply : 'hello — world'
[streaming]  status=200  provider=groq-primary
             TTFT       :  606.8 ms
             total time :  614.9 ms
             ~tokens/s  :   80–150
```

---

## How failover works

1. Request comes in → router reads `"model"` from the JSON body.
2. It picks all providers whose `models` list contains that model (or has `models: []` = catch-all), sorted by `priority`.
3. Tries the first one. If upstream returns `408 / 409 / 425 / 429 / 500 / 502 / 503 / 504 / 522 / 524` **or** the connection fails, it:
   - Puts that provider on cooldown (uses `Retry-After` if present, else `cooldown_seconds`).
   - Silently retries the next candidate.
4. If **all** providers fail, the client gets a single `502` with details of what was tried (`tried: [...]`).
5. Once bytes start streaming to the client, mid-stream failures cannot be retried transparently (would corrupt the SSE stream).

---

## Extra endpoints

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /health` | none | Liveness check. |
| `GET /status` | Bearer | JSON snapshot of each provider (available / cooling down / in-flight). |
| `GET /v1/models` | Bearer | Union of models across providers (from `models` arrays). |
| `/v1/*` | Bearer | Anything else is proxied to the chosen upstream. |

```bash
curl -H "Authorization: Bearer sk-local-apirouter-fallback-2026-change-me" \
     http://127.0.0.1:8787/status
```

---

## Notes

- `providers.json` contains real upstream secrets — **do not commit it** if you push this repo somewhere public.
- The router works fine with a single provider (failover just has nothing to fall over to).
- Rebuild (`go build`) after editing `LocalAPIKey` in `main.go`.
