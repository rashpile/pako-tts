package edge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cannedVoices is the 3-voice catalog returned by the test server's happy-path
// handler. Exercises the three fields the mapper consumes (ShortName, Locale,
// Gender) plus FriendlyName fallback behavior.
func cannedVoices() []edgeVoice {
	return []edgeVoice{
		{
			Name:         "Microsoft Server Speech Text to Speech Voice (en-US, AriaNeural)",
			ShortName:    "en-US-AriaNeural",
			Gender:       "Female",
			Locale:       "en-US",
			FriendlyName: "Microsoft Aria Online (Natural) - English (United States)",
		},
		{
			Name:         "Microsoft Server Speech Text to Speech Voice (de-DE, KatjaNeural)",
			ShortName:    "de-DE-KatjaNeural",
			Gender:       "Female",
			Locale:       "de-DE",
			FriendlyName: "", // exercise FriendlyName-empty → falls back to ShortName
		},
		{
			Name:         "Microsoft Server Speech Text to Speech Voice (ja-JP, NanamiNeural)",
			ShortName:    "ja-JP-NanamiNeural",
			Gender:       "Female",
			Locale:       "ja-JP",
			FriendlyName: "Microsoft Nanami Online (Natural) - Japanese (Japan)",
		},
	}
}

// voicesHandler returns an http.HandlerFunc that emits the canned JSON and
// increments the supplied counter on every call.
func voicesHandler(t *testing.T, calls *int64) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(calls, 1)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(cannedVoices()); err != nil {
			t.Errorf("encode canned voices: %v", err)
		}
	}
}

// newCacheWithServer wires a VoiceCache to a test server. Returns the cache,
// the server (caller closes), and a pointer to the call counter.
func newCacheWithServer(t *testing.T, ttl time.Duration, handler http.Handler) (*VoiceCache, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	c := NewVoiceCache(ttl, &http.Client{Timeout: 5 * time.Second}, nil)
	c.url = srv.URL
	return c, srv
}

func TestVoiceCache_ListSuccess(t *testing.T) {
	var calls int64
	c, srv := newCacheWithServer(t, 0, voicesHandler(t, &calls))
	defer srv.Close()

	voices, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("List: unexpected error: %v", err)
	}
	if got, want := len(voices), 3; got != want {
		t.Fatalf("List: got %d voices, want %d", got, want)
	}
	if got, want := atomic.LoadInt64(&calls), int64(1); got != want {
		t.Fatalf("upstream calls: got %d, want %d", got, want)
	}

	// Verify mapping of the first entry (FriendlyName populated path).
	v := voices[0]
	if v.VoiceID != "en-US-AriaNeural" {
		t.Errorf("VoiceID = %q, want %q", v.VoiceID, "en-US-AriaNeural")
	}
	if v.Name != "Microsoft Aria Online (Natural) - English (United States)" {
		t.Errorf("Name = %q, want FriendlyName value", v.Name)
	}
	if v.Provider != "edge" {
		t.Errorf("Provider = %q, want %q", v.Provider, "edge")
	}
	if v.Language != "en-US" {
		t.Errorf("Language = %q, want %q", v.Language, "en-US")
	}
	if v.Gender != "Female" {
		t.Errorf("Gender = %q, want %q", v.Gender, "Female")
	}

	// Verify FriendlyName-empty fallback uses ShortName for Name.
	if voices[1].Name != "de-DE-KatjaNeural" {
		t.Errorf("voices[1].Name = %q, want fallback to ShortName", voices[1].Name)
	}
}

func TestVoiceCache_ListCachesAcrossCalls(t *testing.T) {
	var calls int64
	c, srv := newCacheWithServer(t, 0, voicesHandler(t, &calls))
	defer srv.Close()

	for i := 0; i < 5; i++ {
		if _, err := c.List(context.Background()); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}
	if got, want := atomic.LoadInt64(&calls), int64(1); got != want {
		t.Errorf("upstream calls: got %d, want %d (cache should be hit after first fetch)", got, want)
	}
}

func TestVoiceCache_ListTTLExpiryTriggersRefetch(t *testing.T) {
	var calls int64
	// Very short TTL so we can force a refresh without time.Sleep gymnastics.
	c, srv := newCacheWithServer(t, 10*time.Millisecond, voicesHandler(t, &calls))
	defer srv.Close()

	if _, err := c.List(context.Background()); err != nil {
		t.Fatalf("first List: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := c.List(context.Background()); err != nil {
		t.Fatalf("second List (post-TTL): %v", err)
	}

	if got, want := atomic.LoadInt64(&calls), int64(2); got != want {
		t.Errorf("upstream calls: got %d, want %d (TTL expired → refetch expected)", got, want)
	}
}

// staleServeHandler succeeds the first N calls (configurable via firstNOK) and
// then returns 503 on subsequent calls. Lets us simulate "first fetch OK, then
// upstream goes down" without coordinating timestamps.
type flakyHandler struct {
	calls    int64
	firstNOK int64
}

func (f *flakyHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	n := atomic.AddInt64(&f.calls, 1)
	if n <= f.firstNOK {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cannedVoices())
		return
	}
	http.Error(w, "upstream down", http.StatusServiceUnavailable)
}

func TestVoiceCache_StaleServeOnFailure(t *testing.T) {
	h := &flakyHandler{firstNOK: 1}
	// Short TTL so the second List call triggers a refresh.
	c, srv := newCacheWithServer(t, 10*time.Millisecond, h)
	defer srv.Close()

	first, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("first List: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("first List: got %d voices, want 3", len(first))
	}

	// Wait past TTL so the next call will attempt a refresh — which will fail.
	time.Sleep(20 * time.Millisecond)

	second, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("second List: expected stale-serve fallback, got error: %v", err)
	}
	if len(second) != 3 {
		t.Errorf("second List: got %d voices, want 3 (stale cache)", len(second))
	}
}

func TestVoiceCache_ErrorOnEmptyCachePlusFailure(t *testing.T) {
	c, srv := newCacheWithServer(t, 0, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := c.List(context.Background())
	if err == nil {
		t.Fatal("List: expected error on empty cache + fetch failure, got nil")
	}
}

func TestVoiceCache_LookupHitAndMiss(t *testing.T) {
	var calls int64
	c, srv := newCacheWithServer(t, 0, voicesHandler(t, &calls))
	defer srv.Close()

	// Lookup before List is populated → miss.
	if _, ok := c.Lookup("en-US-AriaNeural"); ok {
		t.Error("Lookup before List: expected miss, got hit")
	}

	if _, err := c.List(context.Background()); err != nil {
		t.Fatalf("List: %v", err)
	}

	v, ok := c.Lookup("en-US-AriaNeural")
	if !ok {
		t.Fatal("Lookup after List: expected hit, got miss")
	}
	if v.Language != "en-US" {
		t.Errorf("Lookup: Language = %q, want %q", v.Language, "en-US")
	}

	if _, ok := c.Lookup("nope-XX-Voice"); ok {
		t.Error("Lookup unknown voice: expected miss, got hit")
	}
}

func TestVoiceCache_ConcurrentFirstCallCoalescing(t *testing.T) {
	var calls int64
	// Slow handler: sleeps before responding so concurrent goroutines pile up
	// inside singleflight.Do — proves the coalescing works.
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&calls, 1)
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cannedVoices())
	})
	c, srv := newCacheWithServer(t, 0, handler)
	defer srv.Close()

	const n = 10
	var wg sync.WaitGroup
	wg.Add(n)
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			if _, err := c.List(context.Background()); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent List: %v", err)
	}

	if got, want := atomic.LoadInt64(&calls), int64(1); got != want {
		t.Errorf("upstream calls: got %d, want %d (singleflight should coalesce concurrent fetches)", got, want)
	}
}

func TestVoiceCache_JSONMappingSkipsMalformedEntries(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// One valid entry plus one with empty ShortName (should be skipped).
		raw := []edgeVoice{
			{ShortName: "en-US-AriaNeural", Locale: "en-US", Gender: "Female", FriendlyName: "Aria"},
			{ShortName: "", Locale: "xx-XX", Gender: "Other"},
		}
		_ = json.NewEncoder(w).Encode(raw)
	})
	c, srv := newCacheWithServer(t, 0, handler)
	defer srv.Close()

	voices, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(voices) != 1 {
		t.Fatalf("got %d voices, want 1 (malformed entry should be skipped)", len(voices))
	}
	if voices[0].VoiceID != "en-US-AriaNeural" {
		t.Errorf("VoiceID = %q, want %q", voices[0].VoiceID, "en-US-AriaNeural")
	}
}

func TestVoiceCache_NilHTTPClientDefaults(t *testing.T) {
	// Construct with nil client; we don't make a request — just ensure the
	// constructor doesn't panic and assigns a non-nil default client.
	c := NewVoiceCache(0, nil, nil)
	if c.httpClient == nil {
		t.Fatal("NewVoiceCache: httpClient was nil, expected a default client")
	}
	if c.logger == nil {
		t.Fatal("NewVoiceCache: logger was nil, expected a default no-op logger")
	}
}
