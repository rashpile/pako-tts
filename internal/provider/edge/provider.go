// Package edge implements the Microsoft Edge Read Aloud TTS provider.
//
// This file wires the WebSocket Client (client.go), the voice catalog cache
// (voices.go), and the SSML builder (ssml.go) into a type that satisfies the
// domain.TTSProvider interface and is registered by the provider registry.
//
// Concurrency model mirrors gemini: activeJobs is an observational atomic
// counter; the provider does not gate concurrency itself — the registry /
// middleware enforces MaxConcurrent.
package edge

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pako-tts/server/internal/domain"
	"github.com/pako-tts/server/pkg/config"
)

const (
	providerName = "edge"
	providerType = "EdgeProvider"

	// defaultMaxConcurrent is applied when ProviderConfig.MaxConcurrent is zero.
	defaultMaxConcurrent = 4

	// defaultRequestTimeout caps a full synthesis cycle (voice-catalog warm-up
	// + WSS dial + read loop) when the caller's ProviderConfig.Timeout is zero.
	// Matches the documented `timeout: 30s` default in docs/edge.md and the
	// example config.yaml.
	defaultRequestTimeout = 30 * time.Second

	// hardcodedFallbackVoice is the last-resort voice when neither the request,
	// the config default, nor a language-match yields a usable ID.
	hardcodedFallbackVoice = "en-US-AriaNeural"

	// availabilityFreshWindow is how long the cached voice catalog is treated
	// as "the provider is up" without re-probing the upstream voices endpoint.
	availabilityFreshWindow = time.Hour

	// availabilityProbeTimeout caps the cold-cache probe issued from
	// IsAvailable so a hung upstream cannot stall /health.
	availabilityProbeTimeout = 10 * time.Second
)

// synthesizer is the subset of *Client the Provider depends on. Defining it as
// an interface lets provider_test.go inject a fake without bringing up a real
// WebSocket server.
type synthesizer interface {
	Synthesize(ctx context.Context, ssml string) ([]byte, error)
}

// Provider implements domain.TTSProvider for the Microsoft Edge Read Aloud TTS
// service.
type Provider struct {
	client        synthesizer
	voiceCache    *VoiceCache
	defaultVoice  string
	maxConcurrent int
	timeout       time.Duration
	activeJobs    int32
}

// NewProvider constructs a Provider backed by a real WebSocket Client and a
// fresh VoiceCache. defaultVoice may be empty (resolved at request time).
// maxConcurrent <= 0 is replaced with defaultMaxConcurrent.
func NewProvider(defaultVoice string, voicesCacheTTL time.Duration, maxConcurrent int, timeout time.Duration) *Provider {
	return newProvider(NewClient(), NewVoiceCache(voicesCacheTTL, nil), defaultVoice, maxConcurrent, timeout)
}

// NewProviderFromConfig builds a Provider from the shared ProviderConfig. The
// edge provider has no required fields — every config knob has a working
// default. DefaultVoice may be empty (resolved at request time per the
// fallback chain in Synthesize). Timeout=0 falls back to defaultRequestTimeout.
//
// isDefault is accepted for parity with the other provider factories but is
// not stored — Edge does not need to know whether it is the default; the
// registry tracks that separately.
func NewProviderFromConfig(cfg config.ProviderConfig, _ bool) (*Provider, error) {
	return NewProvider(cfg.DefaultVoice, cfg.VoicesCacheTTL, cfg.MaxConcurrent, cfg.Timeout), nil
}

// newProvider is the shared construction path used by NewProvider and the
// test-only helper below. Applies the maxConcurrent / timeout defaults in one
// place so both entry points stay consistent.
func newProvider(client synthesizer, voices *VoiceCache, defaultVoice string, maxConcurrent int, timeout time.Duration) *Provider {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrent
	}
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	return &Provider{
		client:        client,
		voiceCache:    voices,
		defaultVoice:  defaultVoice,
		maxConcurrent: maxConcurrent,
		timeout:       timeout,
	}
}

// newProviderForTest constructs a Provider with caller-supplied collaborators.
// It is package-internal so provider_test.go can inject a fake synthesizer and
// a pre-populated VoiceCache without going through a real WebSocket / HTTP
// dial. The timeout is fixed to defaultRequestTimeout — tests that need a
// custom timeout (e.g. timeout-applies tests) should call newProvider directly.
func newProviderForTest(client synthesizer, voices *VoiceCache, defaultVoice string, maxConcurrent int) *Provider {
	return newProvider(client, voices, defaultVoice, maxConcurrent, defaultRequestTimeout)
}

// Name returns the provider identifier.
func (p *Provider) Name() string {
	return providerName
}

// Type returns the stable provider type identifier (not on the TTSProvider
// interface; available via type assertion, mirrors gemini.Provider.Type()).
func (p *Provider) Type() string {
	return providerType
}

// Synthesize converts text to MP3 audio via the Edge TTS WebSocket endpoint.
//
// Edge serves MP3 natively at 24 kHz / 48 kbps / mono, so no transcoding is
// performed. A "wav" request is rejected with a clear error rather than
// silently lossy-transcoding through the existing PCM pipeline.
func (p *Provider) Synthesize(ctx context.Context, req *domain.SynthesisRequest) (*domain.SynthesisResult, error) {
	atomic.AddInt32(&p.activeJobs, 1)
	defer atomic.AddInt32(&p.activeJobs, -1)

	// Apply the configured per-request timeout AFTER the activeJobs counter so
	// the timeout covers the catalog warm-up AND the WSS dial+read loop. The
	// handler layer (handlers.tts) wraps any returned error as a 503; a
	// context deadline error therefore surfaces as a PROVIDER_UNAVAILABLE with
	// the deadline message preserved.
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	// strings.EqualFold defends against case variants ("WAV", "Wav") leaking
	// in via callers that bypass the handler-layer format validation.
	if strings.EqualFold(req.OutputFormat, "wav") {
		return nil, fmt.Errorf("edge provider supports mp3 only (requested %q)", req.OutputFormat)
	}

	// Warm the cache before voice resolution — both language-match and the
	// post-resolution validation step depend on a populated catalog.
	voices, err := p.voiceCache.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("edge: load voice catalog: %w", err)
	}

	voiceID := p.resolveVoice(req, voices)

	if _, ok := p.voiceCache.Lookup(voiceID); !ok {
		return nil, fmt.Errorf("edge: voice %q not found in catalog", voiceID)
	}

	var speed *float64
	if req.Settings != nil {
		speed = req.Settings.Speed
	}
	ssml := BuildSSML(voiceID, req.Text, speed)

	mp3, err := p.client.Synthesize(ctx, ssml)
	if err != nil {
		return nil, err
	}

	return &domain.SynthesisResult{
		Audio:       bytes.NewReader(mp3),
		ContentType: "audio/mpeg",
		SizeBytes:   int64(len(mp3)),
	}, nil
}

// resolveVoice walks the fallback chain: request voice > config default >
// language-match against the cached catalog > hardcoded fallback. The caller
// is responsible for validating the resolved ID against the cache.
func (p *Provider) resolveVoice(req *domain.SynthesisRequest, voices []domain.Voice) string {
	if req.VoiceID != "" {
		return req.VoiceID
	}
	if p.defaultVoice != "" {
		return p.defaultVoice
	}
	if req.LanguageCode != "" {
		prefix := strings.ToLower(req.LanguageCode)
		for _, v := range voices {
			if strings.HasPrefix(strings.ToLower(v.Language), prefix) {
				return v.VoiceID
			}
		}
	}
	return hardcodedFallbackVoice
}

// ListVoices returns the cached Edge voice catalog, fetching it from upstream
// on the first call.
func (p *Provider) ListVoices(ctx context.Context) ([]domain.Voice, error) {
	return p.voiceCache.List(ctx)
}

// ListModels returns (nil, nil) because Edge TTS has no model concept distinct
// from a voice. Documented as the expected response for such providers on the
// TTSProvider interface.
func (p *Provider) ListModels(_ context.Context) ([]domain.Model, error) {
	return nil, nil
}

// IsAvailable reports whether the provider is currently reachable. The fast
// path returns true when the voice cache was populated within the last hour;
// the slow path issues a short-timeout cache fetch.
//
// We avoid probing the live WebSocket endpoint on every health-check because
// the upstream is sensitive to handshake volume and a missed dial would mark
// the provider unhealthy even when synthesis would have worked.
func (p *Provider) IsAvailable(ctx context.Context) bool {
	if p.voiceCache.IsFreshWithin(availabilityFreshWindow) {
		return true
	}

	probeCtx, cancel := context.WithTimeout(ctx, availabilityProbeTimeout)
	defer cancel()
	_, err := p.voiceCache.List(probeCtx)
	return err == nil
}

// MaxConcurrent returns the configured concurrency cap.
func (p *Provider) MaxConcurrent() int {
	return p.maxConcurrent
}

// ActiveJobs returns the current number of in-flight synthesis calls.
func (p *Provider) ActiveJobs() int {
	return int(atomic.LoadInt32(&p.activeJobs))
}

// Status returns provider runtime status for health checks (mirrors gemini).
func (p *Provider) Status(ctx context.Context) domain.ProviderStatus {
	return domain.ProviderStatus{
		Name:          providerName,
		Available:     p.IsAvailable(ctx),
		ActiveJobs:    p.ActiveJobs(),
		MaxConcurrent: p.maxConcurrent,
	}
}
