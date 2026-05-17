// Package edge implements the Microsoft Edge Read Aloud TTS provider.
//
// This file provides the voice catalog cache. Edge TTS exposes ~400 voices
// across 70+ locales via a publicly reachable HTTPS endpoint. The catalog is
// fetched lazily on the first call to List, cached in memory under
// sync.RWMutex protection, and refreshed when the configured TTL expires.
//
// Concurrent first-call fetchers are coalesced via singleflight so the
// upstream is hit exactly once per cold-cache window. When a refresh fails
// but a previously cached list exists, the stale list is served (with a
// warning log) — this keeps the provider usable through transient upstream
// flakiness. Only an empty cache + fetch failure surfaces as an error.
package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/pako-tts/server/internal/domain"
)

const (
	// trustedClientToken is the static auth token MS embeds in the Edge browser
	// binary. Reverse-engineered from the production Edge build; subject to
	// rotation by Microsoft at any time. Mirrored in client.go (Task 3) — kept
	// inline here to avoid a one-line shared file for v1; refactor to a shared
	// consts.go if a third callsite appears.
	trustedClientToken = "6A5AA1D4EAFF4E9FB37E23D68491D6F4"

	// voicesURL is the HTTPS GET endpoint that returns the JSON voice catalog.
	// Unlike the WSS endpoint, this one only requires the trustedclienttoken
	// query parameter — no Sec-MS-GEC tokens.
	voicesURL = "https://speech.platform.bing.com/consumer/speech/synthesize/readaloud/voices/list?trustedclienttoken=" + trustedClientToken

	// voicesFetchTimeout caps how long a single cold-cache fetch may take.
	// Applied via context.WithTimeout when the caller's context has no deadline.
	voicesFetchTimeout = 10 * time.Second

	// singleflightKey is the fixed dedupe key for List; there is only one
	// catalog so a constant suffices.
	singleflightKey = "voices"
)

// edgeVoice mirrors the JSON shape returned by the upstream voices endpoint.
// Only the fields we map to domain.Voice are decoded; extra fields are ignored.
type edgeVoice struct {
	Name         string `json:"Name"`
	ShortName    string `json:"ShortName"`
	Gender       string `json:"Gender"`
	Locale       string `json:"Locale"`
	FriendlyName string `json:"FriendlyName"`
}

// VoiceCache holds the lazily-fetched Edge TTS voice catalog and serves it
// under RWMutex protection. A singleflight.Group coalesces concurrent first
// fetches so the upstream is hit exactly once per cold-cache window.
type VoiceCache struct {
	mu         sync.RWMutex
	voices     []domain.Voice
	fetchedAt  time.Time
	ttl        time.Duration
	httpClient *http.Client
	sf         singleflight.Group
	logger     *zap.Logger
	// url is the endpoint hit by fetch. Defaults to the production voices URL;
	// overridable from tests so httptest.NewServer can stand in.
	url string
}

// NewVoiceCache constructs a VoiceCache. ttl <= 0 means "cache forever once
// fetched". A nil httpClient is replaced with a default client with a 10s
// timeout. A nil logger is replaced with zap.NewNop so callers never need to
// check for nil before logging.
func NewVoiceCache(ttl time.Duration, httpClient *http.Client, logger *zap.Logger) *VoiceCache {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: voicesFetchTimeout}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &VoiceCache{
		ttl:        ttl,
		httpClient: httpClient,
		logger:     logger,
		url:        voicesURL,
	}
}

// List returns the cached voice catalog, fetching it from upstream on the
// first call or when the configured TTL has elapsed.
//
// Concurrency model:
//   - RLock-guarded fast path returns the cached list when it is fresh.
//   - Otherwise the call upgrades to Lock for a double-check (handles the
//     race where another goroutine fetched between RUnlock and Lock).
//   - The actual fetch is performed inside singleflight.Do, so N concurrent
//     cold-cache callers issue exactly 1 upstream request.
//
// Failure handling:
//   - Fetch failure with a non-empty cache → warn-log, serve stale cache.
//   - Fetch failure with an empty cache → wrapped error.
func (c *VoiceCache) List(ctx context.Context) ([]domain.Voice, error) {
	c.mu.RLock()
	if c.isFresh() {
		v := c.snapshotLocked()
		c.mu.RUnlock()
		return v, nil
	}
	c.mu.RUnlock()

	// Use singleflight to coalesce concurrent fetchers. The block inside Do
	// re-checks freshness under the write lock to cover the case where the
	// "leader" goroutine fetched just before we entered Do.
	result, err, _ := c.sf.Do(singleflightKey, func() (any, error) {
		c.mu.Lock()
		if c.isFresh() {
			v := c.snapshotLocked()
			c.mu.Unlock()
			return v, nil
		}
		c.mu.Unlock()

		fetched, fetchErr := c.fetch(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()

		if fetchErr != nil {
			if len(c.voices) > 0 {
				// Serve-stale path: previous fetch succeeded, this refresh failed.
				c.logger.Warn("edge: voices refresh failed, serving stale cache",
					zap.Error(fetchErr),
					zap.Int("cached_count", len(c.voices)),
					zap.Time("fetched_at", c.fetchedAt),
				)
				return c.snapshotLocked(), nil
			}
			return nil, fmt.Errorf("edge: fetch voices: %w", fetchErr)
		}

		c.voices = fetched
		c.fetchedAt = time.Now()
		return c.snapshotLocked(), nil
	})
	if err != nil {
		return nil, err
	}
	return result.([]domain.Voice), nil
}

// Lookup returns the cached voice for the given voice ID. It does NOT trigger
// a fetch — callers must ensure List has been invoked at least once (the
// provider's Synthesize path does this before resolving the voice).
func (c *VoiceCache) Lookup(voiceID string) (domain.Voice, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, v := range c.voices {
		if v.VoiceID == voiceID {
			return v, true
		}
	}
	return domain.Voice{}, false
}

// isFresh reports whether the cache is populated and (if a TTL is set) was
// fetched within the TTL window. ttl <= 0 means "fresh forever once fetched".
// Caller must hold at least RLock.
func (c *VoiceCache) isFresh() bool {
	if len(c.voices) == 0 {
		return false
	}
	if c.ttl <= 0 {
		return true
	}
	return time.Since(c.fetchedAt) < c.ttl
}

// snapshotLocked returns a copy of the cached voices to avoid handing the
// underlying slice to callers (who might mutate it). Caller must hold the lock.
func (c *VoiceCache) snapshotLocked() []domain.Voice {
	out := make([]domain.Voice, len(c.voices))
	copy(out, c.voices)
	return out
}

// fetch issues a GET to the voices endpoint and decodes the JSON response.
// If the caller's context has no deadline, a voicesFetchTimeout is applied so
// a hung upstream cannot stall callers indefinitely.
func (c *VoiceCache) fetch(ctx context.Context) ([]domain.Voice, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, voicesFetchTimeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http get: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// Drain a snippet of the body for diagnostics; cap to keep errors small.
		const snippetMax = 256
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, snippetMax))
		return nil, fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(snippet))
	}

	var raw []edgeVoice
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode json: %w", err)
	}

	out := make([]domain.Voice, 0, len(raw))
	for _, v := range raw {
		if v.ShortName == "" {
			// Skip malformed entries — without a stable VoiceID the entry is
			// useless to downstream callers. We don't error on the whole list.
			continue
		}
		name := v.FriendlyName
		if name == "" {
			name = v.ShortName
		}
		out = append(out, domain.Voice{
			VoiceID:  v.ShortName,
			Name:     name,
			Provider: "edge",
			Language: v.Locale,
			Gender:   v.Gender,
		})
	}
	return out, nil
}
