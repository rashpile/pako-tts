package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pako-tts/server/internal/domain"
	"github.com/pako-tts/server/pkg/config"
)

// fakeSynthesizer is a stand-in for *Client. It records the SSML it received
// and returns the canned MP3 bytes (or an injected error).
type fakeSynthesizer struct {
	mu          sync.Mutex
	mp3         []byte
	err         error
	calls       int
	lastSSML    string
	lastContext context.Context //nolint:containedctx // test recorder
}

func (f *fakeSynthesizer) Synthesize(ctx context.Context, ssml string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastSSML = ssml
	f.lastContext = ctx
	if f.err != nil {
		return nil, f.err
	}
	out := make([]byte, len(f.mp3))
	copy(out, f.mp3)
	return out, nil
}

func (f *fakeSynthesizer) SSML() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastSSML
}

func (f *fakeSynthesizer) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// newPrePopulatedCache builds a VoiceCache whose internal slice is seeded
// directly — the underlying httpClient is never consulted, which lets tests
// that don't care about the fetch path skip standing up an httptest server.
func newPrePopulatedCache(t *testing.T, voices []domain.Voice) *VoiceCache {
	t.Helper()
	c := NewVoiceCache(0, nil, nil)
	c.voices = voices
	c.fetchedAt = time.Now()
	return c
}

// cachedVoices is the catalog seeded into the pre-populated test cache. Covers
// three distinct locales so the language-match fallback has something real to
// match against.
func cachedVoices() []domain.Voice {
	return []domain.Voice{
		{VoiceID: "en-US-AriaNeural", Provider: "edge", Language: "en-US", Gender: "Female"},
		{VoiceID: "de-DE-KatjaNeural", Provider: "edge", Language: "de-DE", Gender: "Female"},
		{VoiceID: "ja-JP-NanamiNeural", Provider: "edge", Language: "ja-JP", Gender: "Female"},
	}
}

// --- NewProvider / NewProviderFromConfig ---

func TestNewProvider_DefaultsMaxConcurrentWhenZero(t *testing.T) {
	p := NewProvider("", 0, 0, 0)
	if p.MaxConcurrent() != defaultMaxConcurrent {
		t.Errorf("MaxConcurrent: got %d, want %d", p.MaxConcurrent(), defaultMaxConcurrent)
	}
}

func TestNewProvider_RespectsExplicitMaxConcurrent(t *testing.T) {
	p := NewProvider("", 0, 7, 0)
	if p.MaxConcurrent() != 7 {
		t.Errorf("MaxConcurrent: got %d, want %d", p.MaxConcurrent(), 7)
	}
}

func TestNewProvider_DefaultsTimeoutWhenZero(t *testing.T) {
	p := NewProvider("", 0, 0, 0)
	if p.timeout != defaultRequestTimeout {
		t.Errorf("timeout: got %v, want default %v", p.timeout, defaultRequestTimeout)
	}
}

func TestNewProvider_RespectsExplicitTimeout(t *testing.T) {
	p := NewProvider("", 0, 0, 7*time.Second)
	if p.timeout != 7*time.Second {
		t.Errorf("timeout: got %v, want 7s", p.timeout)
	}
}

func TestNewProviderFromConfig_AppliesDefaults(t *testing.T) {
	p, err := NewProviderFromConfig(config.ProviderConfig{Type: "edge"}, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.MaxConcurrent() != defaultMaxConcurrent {
		t.Errorf("MaxConcurrent: got %d, want default %d", p.MaxConcurrent(), defaultMaxConcurrent)
	}
	if p.defaultVoice != "" {
		t.Errorf("defaultVoice: got %q, want empty", p.defaultVoice)
	}
	if p.timeout != defaultRequestTimeout {
		t.Errorf("timeout: got %v, want default %v", p.timeout, defaultRequestTimeout)
	}
}

func TestNewProviderFromConfig_WiresFieldsThrough(t *testing.T) {
	p, err := NewProviderFromConfig(config.ProviderConfig{
		Type:           "edge",
		MaxConcurrent:  3,
		DefaultVoice:   "de-DE-KatjaNeural",
		VoicesCacheTTL: 5 * time.Minute,
		Timeout:        15 * time.Second,
	}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.MaxConcurrent() != 3 {
		t.Errorf("MaxConcurrent: got %d, want 3", p.MaxConcurrent())
	}
	if p.defaultVoice != "de-DE-KatjaNeural" {
		t.Errorf("defaultVoice: got %q, want %q", p.defaultVoice, "de-DE-KatjaNeural")
	}
	if p.voiceCache.ttl != 5*time.Minute {
		t.Errorf("voiceCache.ttl: got %v, want 5m", p.voiceCache.ttl)
	}
	if p.timeout != 15*time.Second {
		t.Errorf("timeout: got %v, want 15s", p.timeout)
	}
}

// --- Name / Type ---

func TestProvider_Name(t *testing.T) {
	p := NewProvider("", 0, 0, 0)
	if p.Name() != "edge" {
		t.Errorf("Name: got %q, want 'edge'", p.Name())
	}
}

func TestProvider_Type(t *testing.T) {
	p := NewProvider("", 0, 0, 0)
	if p.Type() != "EdgeProvider" {
		t.Errorf("Type: got %q, want 'EdgeProvider'", p.Type())
	}
}

// --- MaxConcurrent / ActiveJobs ---

func TestProvider_MaxConcurrent(t *testing.T) {
	p := newProviderForTest(&fakeSynthesizer{}, newPrePopulatedCache(t, cachedVoices()), "", 9)
	if got, want := p.MaxConcurrent(), 9; got != want {
		t.Errorf("MaxConcurrent: got %d, want %d", got, want)
	}
}

func TestProvider_ActiveJobs_Initial(t *testing.T) {
	p := newProviderForTest(&fakeSynthesizer{}, newPrePopulatedCache(t, cachedVoices()), "", 4)
	if got := p.ActiveJobs(); got != 0 {
		t.Errorf("ActiveJobs initial: got %d, want 0", got)
	}
}

// --- ListModels ---

func TestProvider_ListModels_ReturnsNil(t *testing.T) {
	p := newProviderForTest(&fakeSynthesizer{}, newPrePopulatedCache(t, cachedVoices()), "", 4)
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: unexpected error: %v", err)
	}
	if models != nil {
		t.Errorf("ListModels: got %v, want nil (edge has no model concept)", models)
	}
}

// --- Synthesize: voice resolution chain ---

func TestProvider_Synthesize_VoiceResolution(t *testing.T) {
	cannedMP3 := []byte{0xFF, 0xFB, 0x10, 0xC4} // arbitrary "MP3" bytes

	tests := []struct {
		name         string
		defaultVoice string
		req          *domain.SynthesisRequest
		wantVoice    string
	}{
		{
			name:         "request voice wins over config default",
			defaultVoice: "de-DE-KatjaNeural",
			req:          &domain.SynthesisRequest{Text: "hi", VoiceID: "en-US-AriaNeural"},
			wantVoice:    "en-US-AriaNeural",
		},
		{
			name:         "config default used when request voice empty",
			defaultVoice: "de-DE-KatjaNeural",
			req:          &domain.SynthesisRequest{Text: "hallo"},
			wantVoice:    "de-DE-KatjaNeural",
		},
		{
			name:         "language match when request voice and config default both empty",
			defaultVoice: "",
			req:          &domain.SynthesisRequest{Text: "hallo", LanguageCode: "de"},
			wantVoice:    "de-DE-KatjaNeural",
		},
		{
			name:         "hardcoded fallback when nothing matches",
			defaultVoice: "",
			req:          &domain.SynthesisRequest{Text: "hi", LanguageCode: "xx"},
			wantVoice:    hardcodedFallbackVoice,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSynthesizer{mp3: cannedMP3}
			p := newProviderForTest(fake, newPrePopulatedCache(t, cachedVoices()), tc.defaultVoice, 4)

			_, err := p.Synthesize(context.Background(), tc.req)
			if err != nil {
				t.Fatalf("Synthesize: unexpected error: %v", err)
			}
			ssml := fake.SSML()
			wantSubstr := `name="` + tc.wantVoice + `"`
			if !strings.Contains(ssml, wantSubstr) {
				t.Errorf("SSML missing expected voice attribute %q\nfull SSML: %s", wantSubstr, ssml)
			}
		})
	}
}

// --- Synthesize: error paths ---

func TestProvider_Synthesize_WAVRejected(t *testing.T) {
	// Defense-in-depth: even though the API handler validates output_format
	// before this provider sees it, we reject case variants here too.
	tests := []string{"wav", "WAV", "Wav"}
	for _, fmtVal := range tests {
		t.Run("output_format="+fmtVal, func(t *testing.T) {
			fake := &fakeSynthesizer{mp3: []byte{0x00}}
			p := newProviderForTest(fake, newPrePopulatedCache(t, cachedVoices()), "en-US-AriaNeural", 4)

			_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
				Text:         "hello",
				VoiceID:      "en-US-AriaNeural",
				OutputFormat: fmtVal,
			})
			if err == nil {
				t.Fatal("Synthesize(wav): expected error, got nil")
			}
			if !strings.Contains(err.Error(), "mp3 only") {
				t.Errorf("error message should mention 'mp3 only', got: %v", err)
			}
			if fake.Calls() != 0 {
				t.Errorf("client should NOT have been called on rejected request, got %d calls", fake.Calls())
			}
		})
	}
}

func TestProvider_Synthesize_UnknownVoiceRejected(t *testing.T) {
	fake := &fakeSynthesizer{mp3: []byte{0x00}}
	p := newProviderForTest(fake, newPrePopulatedCache(t, cachedVoices()), "", 4)

	_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:    "hello",
		VoiceID: "no-such-voice",
	})
	if err == nil {
		t.Fatal("Synthesize(unknown voice): expected error, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error message should mention 'not found', got: %v", err)
	}
	if fake.Calls() != 0 {
		t.Errorf("client should NOT have been called for unknown voice, got %d calls", fake.Calls())
	}
}

// --- Synthesize: cold-cache language-match flow ---

func TestProvider_Synthesize_ColdCacheLanguageMatchTriggersList(t *testing.T) {
	// Stand up a real voices HTTP server so the cold-cache List call has
	// somewhere to fetch from, then issue a Synthesize with LanguageCode="de"
	// and no preset voice — provider must populate the cache, find a de-*
	// voice and pass it to the synthesizer.
	var fetches int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&fetches, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]edgeVoice{
			{ShortName: "en-US-AriaNeural", Locale: "en-US", Gender: "Female", FriendlyName: "Aria"},
			{ShortName: "de-DE-KatjaNeural", Locale: "de-DE", Gender: "Female", FriendlyName: "Katja"},
		})
	}))
	defer srv.Close()

	cache := NewVoiceCache(0, &http.Client{Timeout: 2 * time.Second}, nil)
	cache.url = srv.URL

	cannedMP3 := []byte{0xFF, 0xFB}
	fake := &fakeSynthesizer{mp3: cannedMP3}
	p := newProviderForTest(fake, cache, "", 4)

	_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:         "hallo",
		LanguageCode: "de",
	})
	if err != nil {
		t.Fatalf("Synthesize: unexpected error: %v", err)
	}
	if got := atomic.LoadInt64(&fetches); got != 1 {
		t.Errorf("expected exactly 1 cold-cache fetch, got %d", got)
	}
	if !strings.Contains(fake.SSML(), `name="de-DE-KatjaNeural"`) {
		t.Errorf("expected de-DE-KatjaNeural in SSML, got: %s", fake.SSML())
	}
}

// --- Synthesize: happy path returns fake's MP3 verbatim with the right shape ---

func TestProvider_Synthesize_HappyPath(t *testing.T) {
	cannedMP3 := []byte{0xFF, 0xFB, 0x10, 0xC4, 0xDE, 0xAD, 0xBE, 0xEF}
	fake := &fakeSynthesizer{mp3: cannedMP3}

	speed := 1.5
	p := newProviderForTest(fake, newPrePopulatedCache(t, cachedVoices()), "", 4)

	res, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:         "hello world",
		VoiceID:      "en-US-AriaNeural",
		OutputFormat: "mp3",
		Settings:     &domain.VoiceSettings{Speed: &speed},
	})
	if err != nil {
		t.Fatalf("Synthesize: unexpected error: %v", err)
	}
	if res.ContentType != "audio/mpeg" {
		t.Errorf("ContentType: got %q, want 'audio/mpeg'", res.ContentType)
	}
	if res.SizeBytes != int64(len(cannedMP3)) {
		t.Errorf("SizeBytes: got %d, want %d", res.SizeBytes, len(cannedMP3))
	}

	var got bytes.Buffer
	if _, err := io.Copy(&got, res.Audio); err != nil {
		t.Fatalf("read audio: %v", err)
	}
	if !bytes.Equal(got.Bytes(), cannedMP3) {
		t.Errorf("audio bytes: got % X, want % X", got.Bytes(), cannedMP3)
	}

	// SSML must carry the resolved voice ID and the +50% rate derived from speed=1.5.
	ssml := fake.SSML()
	if !strings.Contains(ssml, `name="en-US-AriaNeural"`) {
		t.Errorf("SSML missing voice ID, got: %s", ssml)
	}
	if !strings.Contains(ssml, `rate="+50%"`) {
		t.Errorf("SSML missing +50%% rate, got: %s", ssml)
	}
}

func TestProvider_Synthesize_NilSettingsDoesNotPanic(t *testing.T) {
	fake := &fakeSynthesizer{mp3: []byte{0xFF, 0xFB}}
	p := newProviderForTest(fake, newPrePopulatedCache(t, cachedVoices()), "", 4)

	_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:    "hello",
		VoiceID: "en-US-AriaNeural",
		// Settings nil — must default to +0% rate.
	})
	if err != nil {
		t.Fatalf("Synthesize: unexpected error: %v", err)
	}
	if !strings.Contains(fake.SSML(), `rate="+0%"`) {
		t.Errorf("expected default +0%% rate in SSML, got: %s", fake.SSML())
	}
}

func TestProvider_Synthesize_ClientErrorPropagates(t *testing.T) {
	fake := &fakeSynthesizer{err: errors.New("wss dial: connection refused")}
	p := newProviderForTest(fake, newPrePopulatedCache(t, cachedVoices()), "", 4)

	_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:    "hello",
		VoiceID: "en-US-AriaNeural",
	})
	if err == nil {
		t.Fatal("expected client error to propagate, got nil")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("expected upstream error text in result, got: %v", err)
	}
	// The deferred activeJobs decrement must fire even when the client returns
	// an error, otherwise the counter leaks and the provider eventually looks
	// permanently busy to the registry.
	if got := p.ActiveJobs(); got != 0 {
		t.Errorf("ActiveJobs after error: got %d, want 0 (defer should have decremented)", got)
	}
}

// TestProvider_Synthesize_WrapsCacheLoadErrorWithPrefix asserts the
// "load voice catalog" error prefix the provider emits when the cache is
// empty AND the upstream fetch fails. The handler layer surfaces this as a
// 503 with the message intact — callers grep on this prefix.
func TestProvider_Synthesize_WrapsCacheLoadErrorWithPrefix(t *testing.T) {
	// Stand up a voices server that always 503s — fresh cache + failing
	// upstream → wrapped error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	cache := NewVoiceCache(0, &http.Client{Timeout: 2 * time.Second}, nil)
	cache.url = srv.URL

	fake := &fakeSynthesizer{mp3: []byte{0x00}}
	p := newProviderForTest(fake, cache, "", 4)

	_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:    "hello",
		VoiceID: "en-US-AriaNeural",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "load voice catalog") {
		t.Errorf("error = %q, want substring %q", err.Error(), "load voice catalog")
	}
	if fake.Calls() != 0 {
		t.Errorf("client should not have been called when cache load fails, got %d calls", fake.Calls())
	}
}

// TestProvider_Synthesize_AppliesRequestTimeout exercises the timeout wiring:
// with a small per-request timeout configured on the provider, a synthesizer
// that blocks longer than the timeout must surface a deadline error and the
// activeJobs counter must still decrement.
func TestProvider_Synthesize_AppliesRequestTimeout(t *testing.T) {
	// Fake synthesizer that respects the inbound context — if the provider
	// applies its timeout correctly, the context's Done channel fires before
	// the synthesizer ever returns.
	blockSyn := &blockingSynthesizer{}
	p := newProvider(blockSyn, newPrePopulatedCache(t, cachedVoices()), "", 4, 50*time.Millisecond)

	start := time.Now()
	_, err := p.Synthesize(context.Background(), &domain.SynthesisRequest{
		Text:    "hello",
		VoiceID: "en-US-AriaNeural",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout-driven error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want errors.Is(err, context.DeadlineExceeded)", err)
	}
	// Sanity: the call should have unblocked roughly when the timeout fired,
	// not after the synthesizer's natural 5s sleep.
	if elapsed > 2*time.Second {
		t.Errorf("Synthesize took %v; expected near 50ms timeout", elapsed)
	}
	if got := p.ActiveJobs(); got != 0 {
		t.Errorf("ActiveJobs after timeout: got %d, want 0", got)
	}
}

// blockingSynthesizer respects ctx so the test can assert the provider's
// timeout actually fires.
type blockingSynthesizer struct{}

func (b *blockingSynthesizer) Synthesize(ctx context.Context, _ string) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return []byte{0xFF}, nil
	}
}

// --- IsAvailable ---

// TestProvider_IsAvailable_FreshWindowFastPath verifies the fast path: when
// the cache has voices and was fetched within the freshness window, no
// upstream probe is issued.
func TestProvider_IsAvailable_FreshWindowFastPath(t *testing.T) {
	// Stand up a counter server that should never be hit on the fast path.
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&calls, 1)
	}))
	defer srv.Close()
	cache := NewVoiceCache(0, &http.Client{Timeout: 2 * time.Second}, nil)
	cache.url = srv.URL
	// Pre-populate the cache so isFresh() returns true without going to net.
	cache.voices = cachedVoices()
	cache.fetchedAt = time.Now()

	p := newProviderForTest(&fakeSynthesizer{}, cache, "", 4)
	if !p.IsAvailable(context.Background()) {
		t.Fatal("IsAvailable: expected true on fresh cache")
	}
	if got := atomic.LoadInt64(&calls); got != 0 {
		t.Errorf("upstream calls: got %d, want 0 (fast path should not probe)", got)
	}
}

// TestProvider_IsAvailable_ColdCacheTriggersProbe verifies the slow path: an
// empty cache forces a probe; on success the probe populates the cache and
// returns true.
func TestProvider_IsAvailable_ColdCacheTriggersProbe(t *testing.T) {
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]edgeVoice{
			{ShortName: "en-US-AriaNeural", Locale: "en-US", Gender: "Female"},
		})
	}))
	defer srv.Close()
	cache := NewVoiceCache(0, &http.Client{Timeout: 2 * time.Second}, nil)
	cache.url = srv.URL
	// Cache starts empty → fast path fails → probe issued.

	p := newProviderForTest(&fakeSynthesizer{}, cache, "", 4)
	if !p.IsAvailable(context.Background()) {
		t.Fatal("IsAvailable: expected true after successful cold-cache probe")
	}
	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Errorf("upstream calls: got %d, want 1 (cold-cache should probe exactly once)", got)
	}
}

// TestProvider_IsAvailable_ColdCacheFailureReportsUnavailable verifies that a
// failing upstream on an empty cache surfaces as IsAvailable=false.
func TestProvider_IsAvailable_ColdCacheFailureReportsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	cache := NewVoiceCache(0, &http.Client{Timeout: 2 * time.Second}, nil)
	cache.url = srv.URL

	p := newProviderForTest(&fakeSynthesizer{}, cache, "", 4)
	if p.IsAvailable(context.Background()) {
		t.Error("IsAvailable: expected false when cold cache cannot be populated")
	}
}

// --- ListVoices delegates to cache ---

func TestProvider_ListVoices_DelegatesToCache(t *testing.T) {
	cache := newPrePopulatedCache(t, cachedVoices())
	p := newProviderForTest(&fakeSynthesizer{}, cache, "", 4)

	voices, err := p.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices: unexpected error: %v", err)
	}
	if len(voices) != 3 {
		t.Errorf("ListVoices: got %d voices, want 3", len(voices))
	}
}

// --- Status mirrors gemini ---

func TestProvider_Status_PopulatedFields(t *testing.T) {
	p := newProviderForTest(&fakeSynthesizer{}, newPrePopulatedCache(t, cachedVoices()), "", 6)
	status := p.Status(context.Background())
	if status.Name != "edge" {
		t.Errorf("Status.Name: got %q, want 'edge'", status.Name)
	}
	if status.MaxConcurrent != 6 {
		t.Errorf("Status.MaxConcurrent: got %d, want 6", status.MaxConcurrent)
	}
	if status.ActiveJobs != 0 {
		t.Errorf("Status.ActiveJobs: got %d, want 0", status.ActiveJobs)
	}
}
