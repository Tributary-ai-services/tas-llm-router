#!/usr/bin/env python3
# /// script
# requires-python = ">=3.9"
# dependencies = ["openai>=1.40", "anthropic>=0.40"]
# ///
"""Stock-SDK smoke test for the gateway (native proxy, router#132; Plan #23 R6).

Drives the UNMODIFIED OpenAI and Anthropic Python SDKs at a running gateway,
the way a customer would: base_url at the gateway, the tas_qg_live_ token in
the SDK's own api_key slot. Any model the gateway serves can be targeted by
name, so a vendor added by configuration (e.g. `qwen2.5:0.5b` on `ollama`) is
exercised through both SDKs with no code change.

Run (uv resolves the SDKs from the header above):

    GATEWAY_BASE_URL=https://gateway.aiqg.tas.scharber.com \
    GATEWAY_TOKEN=tas_qg_live_... \
    SDK_MODEL=qwen2.5:0.5b \
    uv run scripts/sdk-smoke/stock_sdk_smoke.py

Environment:
    GATEWAY_BASE_URL     gateway root, WITHOUT /v1 (required)
    GATEWAY_TOKEN        gateway token; sent as the SDK api_key (required)
    SDK_MODEL            model for both SDKs (overrides the two below)
    SDK_OPENAI_MODEL     model for the OpenAI SDK   (default gpt-4o-mini)
    SDK_ANTHROPIC_MODEL  model for the Anthropic SDK (default claude-haiku-4-5)
    SDK_ONLY             "openai" or "anthropic" to run one SDK
    SDK_ANTHROPIC_LISTED 1/0: Anthropic models.list() must contain the model
                         (default 1, or 0 when SDK_MODEL is set: only
                         anthropic-kind vendors appear in that list)
    SDK_EXPECT_PROVIDER  if set, X-TAS-Router-Provider must equal it
    SDK_MAX_TOKENS       max output tokens per call (default 32)
    SDK_CA_BUNDLE        CA file for a private-CA host (*.tas.scharber.com);
                         the SDKs' httpx client does not read REQUESTS_CA_BUNDLE

Every call is a real completion billed to the token's tenant, so keep
SDK_MAX_TOKENS small. Exit status is non-zero if any check fails.
"""
from __future__ import annotations

import os
import sys
import traceback

PROMPT = "Reply with the single word: pong"


def env(name: str, default: str | None = None) -> str | None:
    v = os.environ.get(name, "").strip()
    return v or default


BASE = (env("GATEWAY_BASE_URL") or "").rstrip("/")
TOKEN = env("GATEWAY_TOKEN")
if not BASE or not TOKEN:
    sys.exit("GATEWAY_BASE_URL and GATEWAY_TOKEN are required")
if BASE.endswith("/v1"):
    sys.exit("GATEWAY_BASE_URL is the gateway root; drop the trailing /v1")

OPENAI_MODEL = env("SDK_MODEL") or env("SDK_OPENAI_MODEL", "gpt-4o-mini")
ANTHROPIC_MODEL = env("SDK_MODEL") or env("SDK_ANTHROPIC_MODEL", "claude-haiku-4-5")
ONLY = env("SDK_ONLY")
# Whether the Anthropic SDK's models.list() must contain the model: yes for the
# default Anthropic model, no when SDK_MODEL points both SDKs at one model
# (which may belong to an OpenAI-kind vendor). Override with 1/0.
ANTHROPIC_LISTED = env("SDK_ANTHROPIC_LISTED", "0" if env("SDK_MODEL") else "1") == "1"
EXPECT_PROVIDER = env("SDK_EXPECT_PROVIDER")
MAX_TOKENS = int(env("SDK_MAX_TOKENS", "32"))
CA = env("SDK_CA_BUNDLE")


def ca_kwargs(sdk) -> dict:
    # The SDK's own DefaultHttpxClient, so this script never imports the HTTP
    # library directly (its package name has changed under the SDKs before).
    return {"http_client": sdk.DefaultHttpxClient(verify=CA)} if CA else {}


failures: list[str] = []


def check(name: str, fn) -> None:
    try:
        detail = fn()
        print(f"PASS  {name}" + (f"  ({detail})" if detail else ""))
    except Exception as e:  # noqa: BLE001 - report every failure, keep going
        failures.append(name)
        print(f"FAIL  {name}: {e}")
        if env("SDK_DEBUG"):
            traceback.print_exc()


def provider_of(headers) -> str:
    p = headers.get("x-tas-router-provider", "")
    if EXPECT_PROVIDER and p != EXPECT_PROVIDER:
        raise AssertionError(f"served by {p!r}, want {EXPECT_PROVIDER!r}")
    return p


def run_openai() -> None:
    import openai

    c = openai.OpenAI(api_key=TOKEN, base_url=f"{BASE}/v1", **ca_kwargs(openai))
    m = OPENAI_MODEL

    def models():
        ids = [x.id for x in c.models.list()]
        if m not in ids:
            raise AssertionError(f"{m} not in /v1/models ({len(ids)} models)")
        return f"{len(ids)} models, {m} listed"

    def chat():
        raw = c.chat.completions.with_raw_response.create(
            model=m, max_tokens=MAX_TOKENS, messages=[{"role": "user", "content": PROMPT}])
        r = raw.parse()
        text = r.choices[0].message.content or ""
        if not text.strip():
            raise AssertionError("empty completion")
        return f"provider={provider_of(raw.headers)} model={r.model} text={text.strip()[:40]!r}"

    def stream():
        parts = []
        with c.chat.completions.with_streaming_response.create(
                model=m, max_tokens=MAX_TOKENS, stream=True,
                messages=[{"role": "user", "content": PROMPT}]) as resp:
            prov = provider_of(resp.headers)
            for chunk in resp.parse():
                for ch in chunk.choices:
                    if ch.delta and ch.delta.content:
                        parts.append(ch.delta.content)
        if not "".join(parts).strip():
            raise AssertionError("stream produced no text")
        return f"provider={prov} chunks={len(parts)}"

    def stream_helper():
        # The high-level helper is stricter than the iterator (it crashed on
        # delta-less finish chunks before router#132's fix).
        with c.chat.completions.stream(
                model=m, max_tokens=MAX_TOKENS,
                messages=[{"role": "user", "content": PROMPT}]) as s:
            final = s.get_final_completion()
        return f"finish={final.choices[0].finish_reason}"

    check(f"openai  models.list contains {m}", models)
    check(f"openai  chat.completions {m}", chat)
    check(f"openai  chat.completions stream {m}", stream)
    check(f"openai  chat.completions.stream helper {m}", stream_helper)


def run_anthropic() -> None:
    import anthropic

    c = anthropic.Anthropic(api_key=TOKEN, base_url=BASE, **ca_kwargs(anthropic))
    m = ANTHROPIC_MODEL

    def models():
        # The Anthropic-shaped list carries only models of anthropic-KIND
        # providers (models_anthropic.go speaksAnthropic), so an OpenAI-kind
        # vendor's model is correctly absent; /v1/messages still serves it.
        ids = [x.id for x in c.models.list()]
        if m in ids:
            return f"{len(ids)} models, {m} listed"
        if ANTHROPIC_LISTED:
            raise AssertionError(f"{m} not in /v1/models ({len(ids)} models)")
        return f"{len(ids)} models, {m} not listed (not anthropic-kind; expected)"

    def messages():
        raw = c.messages.with_raw_response.create(
            model=m, max_tokens=MAX_TOKENS, messages=[{"role": "user", "content": PROMPT}])
        r = raw.parse()
        text = "".join(b.text for b in r.content if b.type == "text")
        if not text.strip():
            raise AssertionError("empty message")
        return f"provider={provider_of(raw.headers)} model={r.model} text={text.strip()[:40]!r}"

    def stream():
        with c.messages.stream(
                model=m, max_tokens=MAX_TOKENS,
                messages=[{"role": "user", "content": PROMPT}]) as s:
            text = "".join(s.text_stream)
            final = s.get_final_message()
        if not text.strip():
            raise AssertionError("stream produced no text")
        return f"stop_reason={final.stop_reason}"

    check(f"anthropic models.list {m}", models)
    check(f"anthropic messages.create {m}", messages)
    check(f"anthropic messages.stream {m}", stream)


if __name__ == "__main__":
    print(f"gateway={BASE}")
    if ONLY in (None, "openai"):
        run_openai()
    if ONLY in (None, "anthropic"):
        run_anthropic()
    if failures:
        print(f"\n{len(failures)} check(s) failed")
        sys.exit(1)
    print("\nall checks passed")
