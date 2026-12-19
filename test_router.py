"""
Quick latency test for the API Fallback Router.

Hits the local router with model `openai/gpt-oss-120b` and reports:
  - Non-streaming total round-trip time
  - Streaming time-to-first-token (TTFT) and total time
  - Approx tokens/sec (from streamed deltas)
  - Which upstream provider actually served each request (X-Router-Provider header)

Run:
    python test_router.py
    python test_router.py --prompt "explain quantum tunneling in 2 sentences"
    python test_router.py --runs 5
"""

import argparse
import json
import os
import sys
import time

# On Windows the default console codepage mangles non-ASCII (em-dashes, etc.)
# Force UTF-8 on stdout/stderr so replies print cleanly.
for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(encoding="utf-8", errors="replace")
    except (AttributeError, ValueError):
        pass

try:
    import requests
except ImportError:
    sys.exit("This script needs `requests`. Install with:  pip install requests")

# Must match the LocalAPIKey constant in main.go
LOCAL_API_KEY = "sk_Dsr21nIU2DGmYbSBE3DLrHVASLB3w7XkAASKTTqDlA0"

MODEL = "openai/gpt-oss-120b"
DEFAULT_BASE_URL = "http://127.0.0.1:8787/v1"


def load_key(cli_key: str | None) -> str:
    if cli_key:
        return cli_key
    return os.environ.get("OPENAI_API_KEY", LOCAL_API_KEY)


def run_blocking(base_url: str, key: str, prompt: str) -> None:
    url = f"{base_url}/chat/completions"
    payload = {
        "model": MODEL,
        "messages": [{"role": "user", "content": prompt}],
        "stream": False,
    }
    headers = {
        "Authorization": f"Bearer {key}",
        "Content-Type": "application/json",
    }

    t0 = time.perf_counter()
    r = requests.post(url, headers=headers, json=payload, timeout=300)
    elapsed = time.perf_counter() - t0

    provider = r.headers.get("X-Router-Provider", "?")
    print(f"[blocking]   status={r.status_code}  provider={provider}  time={elapsed*1000:8.1f} ms")

    if r.status_code >= 400:
        print(f"             body: {r.text[:400]}")
        return

    data = r.json()
    usage = data.get("usage", {})
    reply = data.get("choices", [{}])[0].get("message", {}).get("content", "")
    print(f"             tokens: prompt={usage.get('prompt_tokens', '?')}"
          f" completion={usage.get('completion_tokens', '?')}"
          f" total={usage.get('total_tokens', '?')}")
    print(f"             reply : {reply[:200].strip()!r}")


def run_streaming(base_url: str, key: str, prompt: str) -> None:
    url = f"{base_url}/chat/completions"
    payload = {
        "model": MODEL,
        "messages": [{"role": "user", "content": prompt}],
        "stream": True,
    }
    headers = {
        "Authorization": f"Bearer {key}",
        "Content-Type": "application/json",
        "Accept": "text/event-stream",
    }

    t0 = time.perf_counter()
    first_token_at: float | None = None
    chunk_count = 0
    text_parts: list[str] = []

    with requests.post(url, headers=headers, json=payload, stream=True, timeout=300) as r:
        provider = r.headers.get("X-Router-Provider", "?")
        if r.status_code >= 400:
            print(f"[streaming]  status={r.status_code}  provider={provider}")
            print(f"             body: {r.text[:400]}")
            return

        # SSE responses often omit an explicit charset; requests then defaults
        # to ISO-8859-1 which mangles UTF-8 tokens. Force UTF-8.
        r.encoding = "utf-8"

        for raw in r.iter_lines(decode_unicode=True):
            if not raw or not raw.startswith("data:"):
                continue
            data_str = raw[5:].strip()
            if data_str == "[DONE]":
                break
            try:
                obj = json.loads(data_str)
            except json.JSONDecodeError:
                continue
            delta = obj.get("choices", [{}])[0].get("delta", {}).get("content")
            if delta:
                if first_token_at is None:
                    first_token_at = time.perf_counter()
                chunk_count += 1
                text_parts.append(delta)

    total_elapsed = time.perf_counter() - t0
    ttft_ms = (first_token_at - t0) * 1000 if first_token_at else float("nan")
    body = "".join(text_parts)
    approx_tokens = max(1, len(body) // 4)  # rough char-per-token estimate
    tps = approx_tokens / total_elapsed if total_elapsed > 0 else 0.0

    print(f"[streaming]  status=200  provider={provider}")
    print(f"             TTFT       : {ttft_ms:8.1f} ms")
    print(f"             total time : {total_elapsed*1000:8.1f} ms")
    print(f"             chunks     : {chunk_count}")
    print(f"             ~tokens/s  : {tps:6.1f}   (approx from chars/4)")
    print(f"             reply      : {body[:200].strip()!r}")


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", default=os.environ.get("OPENAI_BASE_URL", DEFAULT_BASE_URL))
    ap.add_argument("--key", default=None, help="Local router API key (defaults to data/local_key.txt or $OPENAI_API_KEY)")
    ap.add_argument("--prompt", default="Say hello in one short sentence.")
    ap.add_argument("--runs", type=int, default=1, help="How many times to repeat each test")
    ap.add_argument("--skip-blocking", action="store_true")
    ap.add_argument("--skip-streaming", action="store_true")
    args = ap.parse_args()

    key = load_key(args.key)

    print("=" * 70)
    print(f"Router   : {args.base_url}")
    print(f"Model    : {MODEL}")
    print(f"Prompt   : {args.prompt!r}")
    print(f"Runs     : {args.runs}")
    print("=" * 70)

    for i in range(1, args.runs + 1):
        print(f"\n--- run {i}/{args.runs} ---")
        if not args.skip_blocking:
            try:
                run_blocking(args.base_url, key, args.prompt)
            except requests.RequestException as e:
                print(f"[blocking]   ERROR: {e}")
        if not args.skip_streaming:
            try:
                run_streaming(args.base_url, key, args.prompt)
            except requests.RequestException as e:
                print(f"[streaming]  ERROR: {e}")


if __name__ == "__main__":
    main()
