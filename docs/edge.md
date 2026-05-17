# Edge Provider

This document describes how to use the Edge TTS provider through the pako-tts API. It covers configuration, voice list, settings, output formats, the stability caveat, and how to run live tests.

## Overview

The `edge` provider talks to Microsoft Edge's free "Read Aloud" TTS service — the same backend the Edge browser uses for the page-narration feature. It is a **free, no-API-key** tier suitable for development, prototyping, and low-cost workloads.

- **Free**: no API key, no subscription, no per-character cost.
- **High coverage**: ~400 voices across 70+ locales (see [Voices](#voices)).
- **Native MP3**: the upstream returns MP3 (24 kHz, 48 kbps, mono) directly — no transcode step.

> **Stability caveat**: this integration is **reverse-engineered** from the public Edge browser. The endpoint is not officially documented for third-party use. Microsoft can rotate the auth token, change the WebSocket framing, or remove the service at any time. When that happens, this provider will start failing until pako-tts ships a fix. Do not depend on it for production workloads that require strict uptime — use [`elevenlabs`](elevenlabs.md) or [`gemini`](gemini.md) for those.

## Configuration

| Config field | Default | Required | Notes |
|---|---|---|---|
| `default_voice` | `""` | no | Voice ID used when a request omits `voice_id` and no language match is found. Falls back to `en-US-AriaNeural`. |
| `max_concurrent` | `4` | no | Concurrency cap enforced by the registry. |
| `timeout` | `30s` | no | Per-request timeout for the WSS dial and synthesis loop. |
| `voices_cache_ttl` | `0` (forever) | no | How long to cache the voice catalog in memory. `0` caches for the process lifetime. |

Sample `config.yaml` entry:

```yaml
providers:
  list:
    - name: "edge"
      type: "edge"
      default_voice: "en-US-AriaNeural"   # optional; falls back to language match or hardcoded default
      max_concurrent: 4
      timeout: 30s
      voices_cache_ttl: 24h               # optional; 0 = cache forever
```

No API key, no environment variable, no external binary. The provider is self-contained pure Go.

## Voices

Edge exposes ~400 voices across 70+ locales (English, Spanish, German, French, Italian, Portuguese, Chinese, Japanese, Korean, Russian, Arabic, Hindi, and many more). The full catalog is fetched live from the upstream voices endpoint on first call to `ListVoices` and cached in memory according to `voices_cache_ttl`.

```bash
curl http://localhost:8080/api/v1/providers/edge/voices
```

Response (truncated):

```json
{
  "provider": "edge",
  "voices": [
    {
      "voice_id": "en-US-AriaNeural",
      "name": "Microsoft Aria Online (Natural) - English (United States)",
      "provider": "edge",
      "language": "en-US",
      "gender": "Female",
      "preview_url": ""
    },
    {
      "voice_id": "de-DE-KatjaNeural",
      "name": "Microsoft Katja Online (Natural) - German (Germany)",
      "provider": "edge",
      "language": "de-DE",
      "gender": "Female",
      "preview_url": ""
    }
  ]
}
```

The `voice_id` is the upstream `ShortName` field — always of the form `<locale>-<name>Neural` (e.g. `en-US-AriaNeural`, `ja-JP-NanamiNeural`, `zh-CN-XiaoxiaoNeural`).

### Voice resolution

When a request omits `voice_id`, the provider resolves the voice using this fallback chain:

1. `req.voice_id` if set.
2. `default_voice` from `config.yaml` if set.
3. First cached voice whose `Locale` starts with `req.language_code` (e.g. `language_code: "de"` matches `de-DE-KatjaNeural`).
4. Hardcoded fallback: `en-US-AriaNeural`.

Unknown voice IDs return a clear error (`edge: voice "xxx" not found in catalog`) — unlike some providers that silently substitute a default. With ~400 voices, silent substitution would mask user typos.

## Models

Edge TTS has no model concept distinct from voices.

```bash
curl http://localhost:8080/api/v1/providers/edge/models
```

Returns an empty list.

## Synthesis request shape

```json
{
  "text": "Hello world",
  "voice_id": "en-US-AriaNeural",
  "provider": "edge",
  "output_format": "mp3",
  "voice_settings": {
    "speed": 1.0
  }
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `text` | string | — | Required. Sync endpoint enforces `MAX_SYNC_TEXT_LENGTH` (5000 chars). Async has no length limit. |
| `voice_id` | string | resolved per fallback chain above | Use any name from the voices endpoint. |
| `provider` | string | server default provider | Use `"edge"` to force this provider. |
| `output_format` | string | `mp3` | **`mp3` only.** See [Output format](#output-format). |
| `language_code` | string | `""` | ISO 639-1 / locale prefix. Only used for voice fallback matching. |
| `voice_settings.speed` | float | `1.0` | See [Settings](#settings). |

## Settings

Only `voice_settings.speed` is honored. All other `voice_settings` fields are accepted but **silently ignored** (this matches the existing dumb pass-through pattern used by every provider).

### `speed` (recommended range 0.0 – 3.0)

Maps to SSML `<prosody rate="±N%">` in the request envelope. Values outside the recommended range are accepted by the API but silently clamped — the underlying SSML rate is bounded to `[-100%, +200%]`, so `speed=10.0` produces the same audio as `speed=3.0`.

| `speed` | Mapped to | Effect |
|---|---|---|
| `0.5` | `-50%` | Half speed |
| `0.7` | `-30%` | Slower |
| `1.0` (default) | `+0%` | Normal |
| `1.5` | `+50%` | Faster |
| `2.0` | `+100%` | Double speed |
| `3.0` | `+200%` | Maximum (clamp) |

Values are clamped to Edge's accepted range `[-100%, +200%]`. Values at or below `0.0` clamp to `-100%`; values at or above `3.0` clamp to `+200%`.

### Silently ignored

The following fields are accepted in the request body but have no effect on Edge synthesis:

- `voice_settings.stability` — ElevenLabs-specific.
- `voice_settings.similarity_boost` — ElevenLabs-specific.
- `voice_settings.style` — ElevenLabs-specific.
- `voice_settings.use_speaker_boost` — ElevenLabs-specific.
- `voice_settings.style_instructions` — Gemini-specific.

## Output format

Edge TTS returns MP3 natively at 24 kHz, 48 kbps, mono. **MP3 is the only supported format.** Requesting `wav` returns an error:

```bash
curl -X POST http://localhost:8080/api/v1/tts \
  -H "Content-Type: application/json" \
  -d '{"text": "hello", "provider": "edge", "output_format": "wav"}'
```

Response:

```
HTTP/1.1 503 Service Unavailable

edge provider supports mp3 only (requested "wav")
```

No MP3→WAV transcode path is provided — it would be a lossy round-trip with no quality benefit. If you need WAV output, use the [`gemini`](gemini.md) provider (native PCM → WAV via stdlib) or [`elevenlabs`](elevenlabs.md) (`wav` returns raw PCM).

| `output_format` | Content-Type | Audio |
|---|---|---|
| `mp3` (default) | `audio/mpeg` | MP3, 24 kHz, 48 kbps, mono |
| `wav` | — | **Error** — not supported |

## Examples

### Plain synthesis

```bash
curl -X POST http://localhost:8080/api/v1/tts \
  -H "Content-Type: application/json" \
  -d '{"text": "Hello from Edge TTS.", "provider": "edge"}' \
  --output hello.mp3
```

### Pick a non-English voice

```bash
curl -X POST http://localhost:8080/api/v1/tts \
  -H "Content-Type: application/json" \
  -d '{
    "text": "Guten Tag, wie geht es Ihnen?",
    "provider": "edge",
    "voice_id": "de-DE-KatjaNeural"
  }' \
  --output gruss.mp3
```

### Match by language without picking a voice

```bash
curl -X POST http://localhost:8080/api/v1/tts \
  -H "Content-Type: application/json" \
  -d '{
    "text": "こんにちは、お元気ですか？",
    "provider": "edge",
    "language_code": "ja"
  }' \
  --output greeting.mp3
```

The first cached voice whose locale starts with `ja` (e.g. `ja-JP-NanamiNeural`) is used.

### Speed control

```bash
curl -X POST http://localhost:8080/api/v1/tts \
  -H "Content-Type: application/json" \
  -d '{
    "text": "This is going to be read quickly.",
    "provider": "edge",
    "voice_id": "en-US-AriaNeural",
    "voice_settings": {"speed": 1.5}
  }' \
  --output fast.mp3
```

### Async job for long text

```bash
JOB_ID=$(curl -s -X POST http://localhost:8080/api/v1/jobs \
  -H "Content-Type: application/json" \
  -d '{
    "text": "<paste long text here>",
    "provider": "edge",
    "voice_id": "en-US-AriaNeural"
  }' | jq -r .job_id)

curl http://localhost:8080/api/v1/jobs/$JOB_ID
curl http://localhost:8080/api/v1/jobs/$JOB_ID/result --output chapter.mp3
```

## Stability caveat

Edge TTS is a reverse-engineered integration with a service that Microsoft built for the Edge browser, not for third-party use. The implementation depends on:

- A hardcoded `TrustedClientToken` extracted from the Edge browser binary.
- A `Sec-MS-GEC` request-signing scheme also extracted from the browser.
- A custom WebSocket framing protocol with no public spec.
- Specific `Origin` and `User-Agent` headers that mimic the Edge browser extension.

Any of these can change without notice. If MS ships a breaking change, this provider will return errors until pako-tts ships a fix. The failure modes are loud (synthesis returns wrapped network errors, `IsAvailable` returns false), not silent — but uptime depends on the upstream's goodwill. Use [`elevenlabs`](elevenlabs.md) or [`gemini`](gemini.md) for workloads that require strict SLAs.

## Running live tests

The unit test suite mocks the upstream and runs with `make test`. A separate **live** test hits the real Microsoft endpoint and is excluded from the default suite via the `//go:build live` tag.

Run live tests manually:

```bash
go test -tags=live ./internal/provider/edge/
```

These tests dial the real WSS endpoint, fetch the live voice catalog (asserts >100 voices returned including `en-US-AriaNeural`), and synthesize a short test phrase. Use them to verify the upstream still works after dependency upgrades or when investigating a suspected breakage.

## Known limitations

- **MP3 only** — `output_format: wav` returns an error. See [Output format](#output-format).
- **No connection pooling** — each synthesis opens a fresh WSS connection (~200 ms TLS overhead). Acceptable for v1; pooling is a v2 candidate if rapid sequential synthesis becomes a hot path.
- **No pitch or volume control** — `VoiceSettings` does not expose these fields; adding them is a cross-provider change.
- **No expressive styles** — Edge supports named styles (`cheerful`, `sad`, etc.) on ~30 specific voices via `<mstts:express-as>`, but they don't fit cleanly into the shared `VoiceSettings` shape.
- **No word/sentence boundary metadata** — Edge sends timing info in `audio.metadata` frames; v1 ignores them.
- **`voice_settings.stability` / `similarity_boost` / `style` / `use_speaker_boost` / `style_instructions`** — accepted in the request but silently ignored.
