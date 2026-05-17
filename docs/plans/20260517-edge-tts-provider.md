# Add Edge TTS Provider

## Overview

Add a fourth TTS provider (`edge`) using Microsoft Edge's free Read Aloud TTS service (reverse-engineered WebSocket API used by the Edge browser). Mirrors the structure of `internal/provider/gemini/` for compatibility with the existing `domain.TTSProvider` interface.

Positioned as a first-class free tier alongside ElevenLabs/Gemini/selfhosted — no API key required. Stability caveat: Microsoft can change or break the endpoint at any time since it is not officially documented for third-party use. Documented in `docs/edge.md`.

Output is MP3 only (Edge TTS returns MP3 natively at 24kHz/48kbps mono — no transcode needed). If a caller requests `wav`, the provider returns a clear error; no MP3→WAV transcode path is added.

## Context (from discovery)

- Project: pako-tts — Go 1.23+ TTS API server (Chi router, Viper, Zap). Three existing providers: `elevenlabs` (cloud, API key), `gemini` (cloud, API key), `selfhosted` (HTTP backend).
- Test command: `make test` → `go test -v -race ./...`. No e2e suite. `make lint`, `make fmt`, `make build` available.
- Provider interface: `internal/domain/provider.go:12` — `Synthesize`, `ListVoices`, `ListModels`, `IsAvailable`, `MaxConcurrent`, `ActiveJobs`, `Status`, `Name`.
- Provider settings: `internal/domain/voice.go` — `VoiceSettings` has `Stability`, `SimilarityBoost`, `Style`, `Speed`, `UseSpeakerBoost`, `StyleInstructions`. Only `Speed` is meaningful to Edge; other fields are ignored silently (dumb pass-through pattern, no `Capabilities()` interface).
- Registry: `internal/provider/registry/factory.go:19` registers built-in providers via `init()` → `RegisterFactory(name, factory)`. Add `edge` here alongside `elevenlabs`/`selfhosted`/`gemini`.
- Config: `pkg/config/config.go:30` → `ProviderConfig` struct holds per-provider fields. CLAUDE.md warning: `loadProvidersConfig` (config.go:185) uses manual map decoder, NOT mapstructure binding — new fields MUST be added to BOTH the struct tag AND the manual `getString`/`getDuration` call. Adding only the struct tag silently produces zero values.
- Example config: `config.yaml`. Add a new `- name: "edge"` block.
- Recent precedent: gemini provider (mem `docs/plans/completed/20260427-gemini-tts-provider.md`) — same shape: new `internal/provider/edge/` package, factory wired, config fields added in both places, docs page, no UI changes (voices appear automatically via existing `/voices` endpoint).
- Reference for protocol: <https://github.com/rany2/edge-tts> (Python reference impl); MS Edge browser DevTools network inspection.

## Development Approach

- **testing approach**: Regular (code first, then tests in the same task)
- complete each task fully before moving to the next
- make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** — unit tests for new and modified functions, success + error paths
- **CRITICAL: all tests must pass before starting next task** — run `make test`
- **CRITICAL: update this plan file when scope changes during implementation**
- maintain backward compatibility — adding new optional config fields, no breaking changes to JSON API
- atomic commits per task — each commit builds and passes `make test` and `make lint`

## Testing Strategy

- **unit tests**: required for every task
  - `internal/provider/edge/ssml_test.go` — golden-string tests for SSML builder (text escaping `& < > " '`, prosody `rate` formatting, speed clamping at boundaries)
  - `internal/provider/edge/voices_test.go` — `httptest.Server` returning canned voice JSON; verify map→`domain.Voice` conversion, cache hit, TTL expiry, stale-serve-on-fetch-failure with non-empty cache, error-return on fetch-failure with empty cache
  - `internal/provider/edge/client_test.go` — `httptest.Server` upgraded to WebSocket via `nhooyr.io/websocket`; replay recorded MS frame sequences (text config ack, binary audio frames with 2-byte BE header length, `turn.end`); verify framing, binary audio reassembly, error on `turn.end` without audio, error on context cancel during read
  - `internal/provider/edge/provider_test.go` — table-driven tests; assert `MaxConcurrent` gating via atomic counter, voice validation (unknown voice → `ErrVoiceNotFound` before WSS dial), default voice fallback chain (req → cfg → language match → hardcoded `en-US-AriaNeural`), `wav` request → clear error, `ListModels` returns `(nil, nil)`
  - `internal/provider/registry/factory_test.go` — extend to confirm `Get("edge")` returns the provider after factory registration
  - `pkg/config/config_test.go` — extend to cover `DefaultVoice` and `VoicesCacheTTL` field load (verifies manual decoder updates)
- **integration**: covered by the registry-routing test above
- **live smoke test**: `internal/provider/edge/live_test.go` guarded by `//go:build live` build tag — hits the real upstream WSS, run manually with `go test -tags=live ./internal/provider/edge/`, skipped in normal `make test`
- **e2e**: project has no Playwright/Cypress setup; manual browser smoke via the running server is captured under Post-Completion

## Progress Tracking

- mark completed items with `[x]` immediately when done
- add newly discovered tasks with ➕ prefix
- document issues/blockers with ⚠️ prefix
- update plan if implementation deviates from original scope

## Solution Overview

**Architecture**: provider mirrors `gemini/`. New `internal/provider/edge/` package with files: `provider.go`, `client.go` (WebSocket protocol), `voices.go` (HTTP catalog fetch + in-memory cache), `ssml.go` (SSML builder), plus per-file `_test.go`. No external runtime dependency (no Python, no extra binary) — Edge TTS returns MP3 natively so the existing `internal/audio/transcode/` package is not touched.

Synthesis flow:

```
SynthesisRequest
  ↓ (resolve voice: req.VoiceID > cfg.DefaultVoice > language match > "en-US-AriaNeural"; validate against voice cache)
  ↓ (build SSML: <speak><voice name="<id>"><prosody rate="±N%">escaped text</prosody></voice></speak>)
Edge WSS endpoint (one connection per request)
  ↓ (send config message — output format, audio metadata)
  ↓ (send SSML message)
  ↓ (read frames: text = control, binary = audio with 2-byte BE header offset)
  ↓ (concatenate audio bytes until turn.end)
MP3 bytes
  ↓ (req.OutputFormat == "mp3" or "" → return as audio/mpeg; "wav" → error)
SynthesisResult
```

**Key design decisions** (locked from brainstorm):

- Positioning: first-class free tier; ship with stability caveat documented.
- Implementation: pure Go, in-tree (no subprocess, no Python). One WSS connection per synthesis request — no pool (~200ms TLS overhead acceptable for v1; pool is premature optimization).
- WebSocket library: `github.com/coder/websocket` (lighter API surface than `gorilla/websocket`, smaller dep footprint; this is the actively maintained successor to `nhooyr.io/websocket` — the old import path still resolves but new code should use the new path).
- Voice catalog: lazy fetch on first `ListVoices()` call (not at startup — keeps `NewProvider` fast and offline-tolerant). Cache in memory, `sync.RWMutex`-guarded, configurable `VoicesCacheTTL` (default 0 = forever). On fetch failure with non-empty cache → log warning and serve stale. On failure with empty cache → return error.
- Models: `ListModels` returns `(nil, nil)` — Edge TTS has no model concept distinct from voices.
- Settings mapping: only `VoiceSettings.Speed` → SSML `<prosody rate="±N%">`. `1.0` = `+0%`, `1.5` = `+50%`, `0.5` = `-50%`. Clamped to Edge's accepted range `[-100%, +200%]`. All other `VoiceSettings` fields ignored silently (matches existing provider dumb pass-through pattern).
- Default voice resolution (in `Synthesize`): `req.VoiceID` > `cfg.DefaultVoice` > first cached voice whose `Locale` starts with `req.LanguageCode` > hardcoded `"en-US-AriaNeural"`. `Synthesize` always calls `voiceCache.List(ctx)` first to ensure the cache is populated — language-match and validation both depend on it. Validate the resolved voice against the cache before dialing WSS; return `domain.ErrInvalidVoice` (existing sentinel in `internal/domain/errors.go:99`) for unknown voice. Note: gemini's pattern (`provider.go:79-83`) silently substitutes the default for unknown voices instead of erroring — we deliberately diverge here because Edge has ~400 voices and silent substitution would mask user typos.
- Output format: MP3 only (native at `audio-24khz-48kbitrate-mono-mp3`). `req.OutputFormat == "wav"` → return error `"edge provider supports mp3 only"`. No MP3→WAV transcode added (lossy round-trip; existing transcode is PCM→{WAV,MP3}, not MP3→WAV).
- Auth: hardcoded `TrustedClientToken` const (`6A5AA1D4EAFF4E9FB37E23D68491D6F4`) with a code comment explaining provenance (taken from MS Edge browser binary, reverse-engineered).

## Reference Data

**WSS endpoint**:
```
wss://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1?TrustedClientToken=6A5AA1D4EAFF4E9FB37E23D68491D6F4
```

**Voices list endpoint** (HTTPS GET, returns JSON array of ~400 voices):
```
https://speech.platform.bing.com/consumer/speech/synthesize/readaloud/voices/list?trustedclienttoken=6A5AA1D4EAFF4E9FB37E23D68491D6F4
```

**Voice JSON shape** (one element of the array):
```json
{
  "Name": "Microsoft Server Speech Text to Speech Voice (en-US, AriaNeural)",
  "ShortName": "en-US-AriaNeural",
  "Gender": "Female",
  "Locale": "en-US",
  "SuggestedCodec": "audio-24khz-48kbitrate-mono-mp3",
  "FriendlyName": "Microsoft Aria Online (Natural) - English (United States)",
  "Status": "GA",
  "VoiceTag": {
    "ContentCategories": ["News", "Novel"],
    "VoicePersonalities": ["Friendly", "Positive"]
  }
}
```

Mapping to `domain.Voice`: `VoiceID = ShortName`, `Name = ShortName` (or `FriendlyName` if non-empty), `Provider = "edge"`, `Language = Locale`, `Gender = Gender`, `PreviewURL = ""`.

**Output audio format constant**:
```
audio-24khz-48kbitrate-mono-mp3
```

**Required headers on WSS dial** (set via `nhooyr.io/websocket.DialOptions.HTTPHeader`):
```
Origin: chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold
User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36 Edg/130.0.0.0
```

**MS custom message framing** (text frame body):
```
X-RequestId:<32-char hex>\r\n
Content-Type:application/json; charset=utf-8\r\n
X-Timestamp:<ISO 8601 UTC>Z\r\n
Path:speech.config\r\n
\r\n
{"context":{"synthesis":{"audio":{"metadataoptions":{"sentenceBoundaryEnabled":"false","wordBoundaryEnabled":"false"},"outputFormat":"audio-24khz-48kbitrate-mono-mp3"}}}}
```

Then SSML message (second text frame):
```
X-RequestId:<same hex>\r\n
Content-Type:application/ssml+xml\r\n
X-Timestamp:<ISO 8601 UTC>Z\r\n
Path:ssml\r\n
\r\n
<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="en-US"><voice name="en-US-AriaNeural"><prosody rate="+0%" pitch="+0Hz">Hello world</prosody></voice></speak>
```

**Binary audio frame parsing**: each binary frame begins with a 2-byte big-endian header length (uint16), then that many bytes of header text (key:value pairs), then the audio chunk. Strip header, append remaining bytes to MP3 buffer.

**Control frames** (text frames received from server, identified by `Path:` header value):
- `Path:turn.start` — connection acknowledged
- `Path:audio.metadata` — speech timing info (ignored in v1)
- `Path:response` — confirmation
- `Path:turn.end` — synthesis complete; close connection and return buffer

## Technical Details

**ProviderConfig additions** (`pkg/config/config.go`):

```go
type ProviderConfig struct {
    // ...existing fields...
    DefaultVoice   string        `mapstructure:"default_voice"`     // For edge (e.g. "en-US-AriaNeural")
    VoicesCacheTTL time.Duration `mapstructure:"voices_cache_ttl"`  // For edge; 0 = forever
}
```

Manual decoder additions in `loadProvidersConfig` (config.go:219) — CRITICAL per CLAUDE.md:
```go
pc := ProviderConfig{
    // ...existing fields...
    DefaultVoice:   getString(providerMap, "default_voice"),
    VoicesCacheTTL: getDuration(providerMap, "voices_cache_ttl", 0),
}
```

**Example `config.yaml` entry**:
```yaml
- name: "edge"
  type: "edge"
  default_voice: "en-US-AriaNeural"   # optional; falls back to first English voice if unset
  max_concurrent: 4
  timeout: 30s
  voices_cache_ttl: 24h               # optional; 0 = cache forever
```

**Provider struct** (`internal/provider/edge/provider.go`):
```go
type Provider struct {
    client         *Client
    voiceCache     *VoiceCache
    defaultVoice   string
    maxConcurrent  int
    isDefault      bool
    activeJobs     int32
}
```

**Speed → SSML rate mapping** (`internal/provider/edge/ssml.go`):
- `nil` settings or nil `Speed` → `"+0%"`
- `Speed >= 1.0` → `fmt.Sprintf("+%d%%", int((speed-1.0)*100))`
- `Speed < 1.0` → `fmt.Sprintf("-%d%%", int((1.0-speed)*100))`
- Clamp final integer to `[-100, +200]`

**Voice cache struct** (`internal/provider/edge/voices.go`):
```go
type VoiceCache struct {
    mu         sync.RWMutex
    voices     []domain.Voice
    fetchedAt  time.Time
    ttl        time.Duration
    httpClient *http.Client
    sf         singleflight.Group  // coalesces concurrent first-call fetches
    logger     *zap.Logger         // or stdlib log — match existing provider conventions
}
```

**Errors returned by the provider**:

The TTS handler currently converts any `provider.Synthesize` error into `domain.ErrProviderUnavailable.WithMessage(err.Error())` (`internal/api/handlers/tts.go:129`). That means the provider does NOT need to return the typed `*APIError` sentinels — a plain `fmt.Errorf` with a clear message will surface as a 503 with the message visible. The same applies for unknown-voice. The provider returns plain errors:

```go
// wav requested
return nil, fmt.Errorf("edge provider supports mp3 only (requested %q)", req.OutputFormat)

// unknown voice (after voice cache lookup miss)
return nil, fmt.Errorf("edge: voice %q not found in catalog", voiceID)
```

Tests assert on substring (`"mp3 only"`, `"not found"`) rather than `errors.Is` — matches existing gemini/elevenlabs test style. We intentionally do NOT return `domain.ErrInvalidVoice` / `domain.ErrInvalidFormat` because the handler layer (`handlers/tts.go:91-93`) treats those as request-validation errors for the whole API and is already invoked before `Synthesize`; per-provider limitations belong in the provider-error path.

## What Goes Where

- **Implementation Steps**: all code changes, tests, config schema, factory wiring, docs/edge.md, README mention.
- **Post-Completion**: manual browser smoke test, run live test with `-tags=live`.

## Implementation Steps

### Task 0: Standalone POC — confirm Edge TTS API still works

**Goal:** before committing to the full plan, prove the reverse-engineered protocol still works end-to-end. If MS has rotated the `TrustedClientToken` or changed framing, the entire plan is dead; we want to discover that in 30 minutes, not at Task 4.

**Files:**
- Create: `scripts/edge-poc/main.go` (throwaway — deleted in Task 10)

- [x] add `github.com/coder/websocket` dependency early: `go get github.com/coder/websocket@latest && go mod tidy`
- [x] write a minimal standalone `main.go` (~80 LOC, no abstractions, no tests) that:
  - GETs the voices list URL, parses JSON, prints the first 3 entries (proves voices endpoint still serves)
  - dials the WSS URL with `Origin` + `User-Agent` headers
  - sends a config message (text frame, MS framing, JSON body declaring `audio-24khz-48kbitrate-mono-mp3`)
  - sends an SSML message (text frame, MS framing, hardcoded SSML for `en-US-AriaNeural` + `"Hello world"`)
  - reads frames in a loop, concatenates binary frame audio (stripping the 2-byte BE header), exits on `Path:turn.end`
  - writes the MP3 bytes to `out.mp3` and prints byte count
- [x] run: `go run ./scripts/edge-poc/`
- [x] MANUAL verification (skipped - not automatable; out.mp3 was generated successfully and is 11088 bytes — user can play manually). `file out.mp3` confirms `MPEG ADTS, layer III, v2, 48 kbps, 24 kHz, Monaural` — matches `audio-24khz-48kbitrate-mono-mp3` exactly.
- [x] DECISION POINT: POC succeeded — voices endpoint OK (322 voices listed), WSS protocol OK (turn.start/response/turn.end frames received), produced out.mp3 of 11088 bytes (valid MP3).
- [x] no automated tests in this task — POC is a one-shot sanity check; full tests come in Tasks 1-4
- [x] commit POC under message like `chore: edge-tts protocol POC` so the working reference stays in git history for Task 3
- [x] run `make fmt && make lint && make build` — must pass before Task 1

➕ **Discovery during POC**: MS now requires `Sec-MS-GEC` and `Sec-MS-GEC-Version` query parameters on the WSS URL — without them the handshake returns 403. The POC implements the token generation algorithm per github.com/rany2/edge-tts/blob/master/src/edge_tts/drm.py: SHA-256 of `(current_time_in_win_filetime_ticks_rounded_to_5min_boundary)(TRUSTED_CLIENT_TOKEN)`, uppercase hex. Task 3 (Client) must port this same logic — added to provenance comment requirements.

### Task 1: Add github.com/coder/websocket dependency and SSML builder

**Files:**
- Modify: `go.mod`
- Modify: `go.sum`
- Create: `internal/provider/edge/ssml.go`
- Create: `internal/provider/edge/ssml_test.go`

- [x] confirm `github.com/coder/websocket` is already in `go.mod` from Task 0; if not, add it: `go get github.com/coder/websocket@latest && go mod tidy`
- [x] create `internal/provider/edge/ssml.go` with `BuildSSML(voiceID, text string, speed *float64) string` function — escape `& < > " '` in text, format `<prosody rate="±N%">` with clamped speed, wrap in `<speak>`/`<voice>` envelope using `xml:lang` derived from voice locale prefix (e.g. `en-US-AriaNeural` → `en-US`)
- [x] add `formatRate(speed *float64) string` helper with the mapping from Technical Details
- [x] write golden-string tests in `ssml_test.go` for: nil settings → `+0%`, `Speed=1.0`, `Speed=1.5`, `Speed=0.5`, `Speed=3.0` (clamped to `+200%`), `Speed=0.0` (clamped to `-100%`), text containing `& < > " '` (verify XML escaping)
- [x] run `make fmt && make lint && make test` — must pass before Task 2

### Task 2: Add voice catalog fetch + in-memory cache

**Files:**
- Create: `internal/provider/edge/voices.go`
- Create: `internal/provider/edge/voices_test.go`

- [x] create `VoiceCache` struct with `sync.RWMutex`, `voices []domain.Voice`, `fetchedAt time.Time`, `ttl time.Duration`, `httpClient *http.Client`, plus a `singleflight.Group` to coalesce concurrent fetches (import `golang.org/x/sync/singleflight`)
- [x] add `NewVoiceCache(ttl time.Duration, httpClient *http.Client) *VoiceCache` constructor — default httpClient with 10s timeout if nil
- [x] add `(c *VoiceCache) List(ctx context.Context) ([]domain.Voice, error)` — RLock fast path returns cached if fresh; otherwise upgrade to Lock, re-check freshness (double-checked locking), then use `singleflight.Do("fetch", ...)` to dedupe concurrent first-call fetchers; refresh when `ttl > 0 && time.Since(fetchedAt) > ttl`; on fetch failure with non-empty cache → log warning, return cached; on failure with empty cache → return wrapped error
- [x] add `(c *VoiceCache) Lookup(voiceID string) (domain.Voice, bool)` — RLock-guarded read; returns cached voice for validation (does NOT trigger fetch; assumes List was called)
- [x] add private `fetch(ctx context.Context) ([]domain.Voice, error)` — GET the voices URL, decode JSON, map to `domain.Voice`
- [x] write tests in `voices_test.go`: success fetch (httptest returning canned 3-voice JSON), cache hit on second call, TTL expiry triggers refetch, stale-serve-on-failure (first call succeeds, second call hits failing endpoint, returns stale), error on empty cache + failure, JSON mapping correctness (`ShortName`→`VoiceID`, `Locale`→`Language`), **concurrent first-call coalescing** (spawn 10 goroutines calling `List` against a server that counts requests; assert exactly 1 upstream fetch)
- [x] run `make fmt && make lint && make test` — must pass before Task 3

### Task 3: Add WebSocket client (config + SSML messages, binary frame reassembly)

**Files:**
- Create: `internal/provider/edge/client.go`
- Create: `internal/provider/edge/client_test.go`

- [x] create `Client` struct holding base WSS URL and optional dial options (`HTTPHeader` for `Origin`/`User-Agent`)
- [x] add `NewClient() *Client` constructor with hardcoded WSS URL constant and `TrustedClientToken` const (with code comment explaining reverse-engineered provenance and stability caveat)
- [x] add `Synthesize(ctx context.Context, ssml string) ([]byte, error)` — generate 32-char hex `X-RequestId`, dial WSS via `nhooyr.io/websocket.Dial`, send config message (text frame with MS framing + JSON body declaring `audio-24khz-48kbitrate-mono-mp3`), send SSML message (text frame with MS framing + body), loop reading frames
- [x] in read loop: text frames → parse `Path:` header, log other paths, exit on `Path:turn.end`; binary frames → read first 2 bytes big-endian as header length, skip header bytes, append remaining bytes to buffer
- [x] return concatenated MP3 bytes; on context cancel or unexpected close → return wrapped error
- [x] add helper to build the MS message framing (timestamp formatted as RFC3339 UTC with `Z`)
- [x] write tests in `client_test.go`: spin up `httptest.NewServer` with handler that calls `websocket.Accept` (coder/websocket), reads config message + SSML message (assert framing structure), sends back canned binary audio frames + `turn.end`, verify reassembled MP3 bytes match. Cover the following cases:
  - happy path: 2 binary audio frames + `turn.end` → reassembled MP3 bytes match concatenation
  - **assert `Origin` and `User-Agent` headers** reach the test server (guards against future regression — upstream requires them)
  - `turn.end` received without any audio frame → expect wrapped error
  - context cancel mid-read → expect wrapped context error (`errors.Is(err, context.Canceled)`)
  - malformed binary frame: header length larger than frame body → expect wrapped parse error
  - text frame with unknown `Path:` value interleaved before `turn.end` → ignored, synthesis still succeeds
  - server closes connection without sending `turn.end` → expect wrapped error
- [x] run `make fmt && make lint && make test` — must pass before Task 4

### Task 4: Add Provider implementing TTSProvider interface

**Files:**
- Create: `internal/provider/edge/provider.go`
- Create: `internal/provider/edge/provider_test.go`

- [x] define an unexported `synthesizer` interface in `provider.go`: `type synthesizer interface { Synthesize(ctx context.Context, ssml string) ([]byte, error) }` — `*Client` satisfies it implicitly
- [x] create `Provider` struct (see Technical Details) implementing `domain.TTSProvider`; the `client` field is typed as `synthesizer` (not `*Client`) so tests can inject fakes
- [x] add `NewProvider(defaultVoice string, voicesCacheTTL time.Duration, maxConcurrent int, isDefault bool) *Provider` constructor — calls `NewClient()` internally
- [x] add `NewProviderFromConfig(cfg config.ProviderConfig, isDefault bool) (*Provider, error)` — apply defaults: `MaxConcurrent` falls back to `4` if zero; `DefaultVoice` may be empty (resolved at request time)
- [x] add test-only helper `newProviderForTest(client synthesizer, voices *VoiceCache, defaultVoice string, maxConcurrent int) *Provider` in `provider.go` (lowercase, package-internal — used by `provider_test.go` to inject a fake `synthesizer` and a pre-populated `VoiceCache`)
- [x] implement `Name() string` returning `"edge"` and `Type() string` returning `"EdgeProvider"` (matches gemini pattern at gemini/provider.go:64)
- [x] implement `Synthesize`: increment/decrement `activeJobs` via `atomic` (observational counter only — actual concurrency capping is the registry/middleware's job, matching gemini's pattern at `gemini/provider.go:70-71`); reject `req.OutputFormat == "wav"` with `fmt.Errorf("edge provider supports mp3 only (requested %q)", req.OutputFormat)` (handler converts to 503 with message — see Technical Details > Errors); call `voiceCache.List(ctx)` first to warm the cache (required because language-match and validation both depend on it); resolve voice via fallback chain (req → cfg → language-match → `"en-US-AriaNeural"`); validate via `voiceCache.Lookup` → return `fmt.Errorf("edge: voice %q not found in catalog", voiceID)` if missing; build SSML via `BuildSSML`; call `client.Synthesize`; return `&domain.SynthesisResult{Audio: bytes.NewReader(mp3), ContentType: "audio/mpeg", SizeBytes: int64(len(mp3))}`
- [x] implement `ListVoices` delegating to `voiceCache.List`
- [x] implement `ListModels` returning `(nil, nil)` per the interface comment at `internal/domain/provider.go:24`
- [x] implement `IsAvailable`: return `true` if cache is non-empty and was fetched within the last hour (`time.Since(voiceCache.fetchedAt) < time.Hour`); otherwise attempt a short-context `voiceCache.List` (10s timeout via `context.WithTimeout`) and return `err == nil`. Avoids hammering the upstream voices endpoint (hundreds of KB) on every `/health` poll.
- [x] implement `MaxConcurrent`, `ActiveJobs` (atomic load), `Status` (mirror gemini at gemini/provider.go:171)
- [x] do NOT implement an `Info()` method — registry builds `ProviderInfo` directly from interface methods (`registry/registry.go:83-95`); gemini's `Info()` is unused
- [x] write table-driven tests in `provider_test.go` using `newProviderForTest` with a fake `synthesizer` (returns canned MP3 bytes; records the SSML it received): voice resolution chain (4 cases — request voice, config default, language match against pre-populated cache, hardcoded fallback when cache lacks the requested locale); `wav` request → error message contains `"mp3 only"`; unknown voice → error message contains `"not found"`; `LanguageCode="de"` on cold cache → first triggers `voiceCache.List`, then picks a `de-*` voice (use httptest-backed cache); `MaxConcurrent()` getter returns the configured value (NO N+1-goroutine gating test — the provider doesn't enforce gating, the registry does); `ListModels` returns `(nil, nil)`; `Synthesize` happy path returns the fake's MP3 bytes verbatim with correct `ContentType`/`SizeBytes`; verify the fake's recorded SSML contains the expected voice ID and rate
- [x] run `make fmt && make lint && make test` — must pass before Task 5

### Task 5: Wire factory and add config schema fields

**Files:**
- Modify: `internal/provider/registry/factory.go`
- Modify: `internal/provider/registry/factory_test.go`
- Modify: `pkg/config/config.go`
- Modify: `pkg/config/config_test.go`

- [x] add `import "github.com/pako-tts/server/internal/provider/edge"` to `factory.go`
- [x] add `RegisterFactory("edge", edgeFactory)` line in `init()` (factory.go:19)
- [x] add `edgeFactory` function mirroring `geminiFactory` (factory.go:47) — `return edge.NewProviderFromConfig(cfg, isDefault)`
- [x] add `DefaultVoice string` and `VoicesCacheTTL time.Duration` fields to `ProviderConfig` struct (config.go:30) with `mapstructure` tags and `// For edge` comments
- [x] **CRITICAL** (CLAUDE.md): add `DefaultVoice: getString(providerMap, "default_voice")` and `VoicesCacheTTL: getDuration(providerMap, "voices_cache_ttl", 0)` to `loadProvidersConfig` manual decoder (config.go:219)
- [x] extend `factory_test.go` to assert `Get("edge")` returns a provider after factory registration (mirror existing gemini assertion if present, otherwise add one)
- [x] extend `config_test.go` with a YAML fixture that includes an `edge` provider with both new fields set; verify both fields are decoded correctly (this proves the manual decoder is updated, not just the struct tag)
- [x] run `make fmt && make lint && make test` — must pass before Task 6

### Task 6: Add live smoke test (build-tagged)

**Files:**
- Create: `internal/provider/edge/live_test.go`

- [x] create `live_test.go` with `//go:build live` build tag at top of file
- [x] add `TestLive_Synthesize` test that constructs a real provider, calls `ListVoices` (asserts >100 voices returned), then calls `Synthesize` with `"Hello world from Edge TTS"` and `en-US-AriaNeural`, asserts MP3 bytes returned (non-zero length, optional sanity check on MP3 magic bytes `0xFF 0xFB` or `ID3`)
- [x] add `TestLive_ListVoices` that asserts the voices include `en-US-AriaNeural`
- [x] verify normal `make test` does NOT run these tests (no build tag set)
- [x] verify `go test -tags=live ./internal/provider/edge/` DOES run them (manual smoke; document in docs/edge.md)
- [x] run `make fmt && make lint && make test` — must pass before Task 7

### Task 7: Update example config.yaml

**Files:**
- Modify: `config.yaml`

- [x] add commented-out `edge` provider block to `config.yaml` (mirroring the gemini/selfhosted entries) with all available fields shown (`name`, `type`, `default_voice`, `max_concurrent`, `timeout`, `voices_cache_ttl`) and inline comments explaining each
- [x] keep `default: "elevenlabs"` — do NOT change the default provider as part of this plan
- [x] no tests required for this task (config example only); YAML validity is covered transitively by `pkg/config/config_test.go` parsing the same shape in Task 5 — manual server-start check moved to Post-Completion
- [x] run `make fmt && make lint && make test` — must pass before Task 8

### Task 8: Write docs/edge.md

**Files:**
- Create: `docs/edge.md`

- [x] create `docs/edge.md` mirroring the structure of `docs/elevenlabs.md` and `docs/gemini.md`
- [x] sections: Overview (free, no API key, reverse-engineered, MS-may-break disclaimer), Configuration (yaml example, field reference), Voices (~400 across 70+ locales, fetched live from upstream voices endpoint, cached per `voices_cache_ttl`), Settings (only `Speed` honored — mapped to SSML `<prosody rate>`; all others silently ignored), Output Format (MP3 only — `wav` requests return an error), Stability Caveat (one paragraph), Running Live Tests (`go test -tags=live ./internal/provider/edge/`)
- [x] no code tests; this task delivers documentation
- [x] run `make fmt && make lint && make test` — must pass before Task 9

### Task 9: Verify acceptance criteria

- [x] verify provider appears in `/providers` API response when `edge` is configured — confirmed: `GET /api/v1/providers` returned `{"providers":[{"name":"edge","type":"EdgeProvider","max_concurrent":4,"is_default":true,"is_available":true}],"default_provider":"edge"}`
- [x] verify `/voices?provider=edge` returns the cached voice list — confirmed via `GET /api/v1/providers/edge/voices`: 322 voices returned (note: actual endpoint is `/providers/{name}/voices`, not `/voices?provider=`)
- [x] verify `POST /tts` with `provider=edge`, `voice_id=en-US-AriaNeural`, `text="Hello"`, `output_format=mp3` returns playable MP3 audio — confirmed: HTTP 200, `/tmp/edge-verify-hello.mp3` is 9648 bytes, `file` reports `MPEG ADTS, layer III, v2, 48 kbps, 24 kHz, Monaural`
- [x] verify `POST /tts` with `provider=edge`, `output_format=wav` returns the expected error — confirmed: HTTP 503 with `{"error":{"code":"PROVIDER_UNAVAILABLE","message":"edge provider supports mp3 only (requested \"wav\")"}}` (handler wraps provider errors as `PROVIDER_UNAVAILABLE` per Technical Details note in this plan; message surface is correct)
- [x] verify `POST /tts` with `provider=edge` and unknown voice returns `ErrVoiceNotFound` — confirmed: HTTP 503 with `{"error":{"code":"PROVIDER_UNAVAILABLE","message":"edge: voice \"nonexistent-voice\" not found in catalog"}}` (same wrapping pattern as above — provider returns plain error, handler wraps it; matches Technical Details > Errors)
- [x] verify `POST /tts` with `provider=edge` and `voice_settings.speed=1.5` produces audibly faster speech (manual listen) — manual listen skipped (not automatable); smoke check: same text/voice produced 9648 bytes at speed 1.0 vs 6480 bytes at speed 1.5 (67% size, matching ~1.5x speedup); both files are valid MP3s per `file`
- [x] verify config without `default_voice` still works (falls back via language match or hardcoded default) — confirmed: with `default_voice: ""` config and request `{"provider":"edge","text":"Hello","language_code":"en","output_format":"mp3"}`, HTTP 200 returned, 5904-byte valid MP3 produced
- [x] verify `make test` passes (without `-tags=live`) — confirmed: all packages pass including `internal/provider/edge`, `internal/provider/registry`, `pkg/config`
- [x] verify `make lint` passes — confirmed: `golangci-lint run ./...` reports `0 issues.`
- [x] verify `make build` produces a working binary — confirmed: `bin/pako-tts` built successfully and ran end-to-end during this verification
- [x] manually run `go test -tags=live ./internal/provider/edge/` against the real upstream and confirm pass — confirmed: `TestLive_Synthesize` (0.94s) and `TestLive_ListVoices` (0.13s) both PASS

### Task 10: [Final] Update documentation and archive plan

**Files:**
- Modify: `README.md` (if it lists providers)
- Modify: `CLAUDE.md` (if a new pattern was discovered worth recording)
- Move: this plan → `docs/plans/completed/`

- [ ] update `README.md` provider list/feature matrix to include `edge` (free, no API key, MP3-only)
- [ ] update `CLAUDE.md` only if implementation revealed a pattern worth recording (e.g., new transcode shape) — otherwise leave alone
- [ ] delete the throwaway POC: `rm -rf scripts/edge-poc/` (the working reference is preserved in git history via the Task 0 commit)
- [ ] move this plan: `mkdir -p docs/plans/completed && mv docs/plans/20260517-edge-tts-provider.md docs/plans/completed/`

## Post-Completion

*Items requiring manual intervention or external systems — no checkboxes, informational only*

**Manual verification**:

- Start server with `edge` provider configured; open browser UI; select `edge` from the provider dropdown; confirm the voice dropdown populates with ~400 voices; submit a synthesis request; play the returned MP3 in the UI player.
- Try several voices across different locales (e.g. `en-US-AriaNeural`, `de-DE-KatjaNeural`, `ja-JP-NanamiNeural`, `zh-CN-XiaoxiaoNeural`) to confirm broad locale coverage works.
- Try `voice_settings.speed=1.5` and `0.7` via the UI advanced controls; verify audible difference.

**External system updates** (if applicable):

- None — Edge TTS requires no API key, no Docker image changes, no CI changes, no third-party account setup. The dependency on `nhooyr.io/websocket` is purely Go and tracked in `go.mod`/`go.sum`.
- If upstream MS endpoint ever breaks, the failure surface is: `IsAvailable` returns false, `Synthesize` returns wrapped network error, voices list refresh fails (stale cache served until process restart). No silent degradation.

**Known non-goals (deferred)**:

- Connection pooling for WSS (premature in v1; revisit if rapid sequential synthesis becomes a hot path).
- Pitch/Volume settings (would require extending the shared `VoiceSettings` struct; not worth the cross-provider change for v1).
- Named expressive styles (`cheerful`, `sad`, etc.) — only supported by ~30 specific Edge voices via `<mstts:express-as>`; doesn't fit cleanly into the current `VoiceSettings` shape.
- MP3→WAV transcode path (lossy round-trip; document MP3-only instead).
- Word/sentence boundary metadata (Edge sends these in `audio.metadata` text frames; v1 ignores them).
