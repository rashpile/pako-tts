package edge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
	// Use an injectable clock so the test doesn't depend on real-time sleep —
	// jump time forward past the TTL without blocking.
	clock := newTestClock(time.Unix(1_700_000_000, 0))
	restore := overrideTimeNow(clock.Now)
	defer restore()

	c, srv := newCacheWithServer(t, 1*time.Second, voicesHandler(t, &calls))
	defer srv.Close()

	if _, err := c.List(context.Background()); err != nil {
		t.Fatalf("first List: %v", err)
	}
	// Advance well past the TTL window.
	clock.Advance(2 * time.Second)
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
	// Inject a fake clock so we can force "TTL elapsed" without time.Sleep —
	// previously this used a 20ms sleep against a 10ms TTL which was flaky
	// under heavy CI load.
	clock := newTestClock(time.Unix(1_700_000_000, 0))
	restore := overrideTimeNow(clock.Now)
	defer restore()

	c, srv := newCacheWithServer(t, 1*time.Second, h)
	defer srv.Close()

	first, err := c.List(context.Background())
	if err != nil {
		t.Fatalf("first List: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("first List: got %d voices, want 3", len(first))
	}

	// Advance the clock past the TTL — the next call attempts a refresh
	// which fails (handler returns 503 after firstNOK=1).
	clock.Advance(2 * time.Second)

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

// deadlineCapturingTransport wraps an http.RoundTripper and records the
// deadline of the request context it receives. Used by the fetch-timeout
// tests below to assert that fetch wraps a background context in WithTimeout
// while leaving caller-supplied deadlines intact.
type deadlineCapturingTransport struct {
	inner    http.RoundTripper
	mu       sync.Mutex
	deadline time.Time
	ok       bool
}

func (d *deadlineCapturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	dl, ok := req.Context().Deadline()
	d.mu.Lock()
	d.deadline, d.ok = dl, ok
	d.mu.Unlock()
	return d.inner.RoundTrip(req)
}

// TestVoiceCache_FetchAppliesTimeoutWhenContextHasNoDeadline exercises the
// `if _, hasDeadline := ctx.Deadline(); !hasDeadline { ... }` branch in fetch.
// We assert the *outgoing* request context carries a deadline by inspecting
// it from a custom RoundTripper.
func TestVoiceCache_FetchAppliesTimeoutWhenContextHasNoDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cannedVoices())
	}))
	defer srv.Close()

	tr := &deadlineCapturingTransport{inner: http.DefaultTransport}
	c := NewVoiceCache(0, &http.Client{Transport: tr, Timeout: 5 * time.Second}, nil)
	c.url = srv.URL

	if _, err := c.List(context.Background()); err != nil {
		t.Fatalf("List: unexpected error: %v", err)
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.ok {
		t.Error("fetch should apply a deadline when the caller's context has none")
	}
}

// TestVoiceCache_FetchKeepsCallerDeadline verifies the other branch: when the
// caller's context already has a deadline, fetch leaves it alone rather than
// shortening or extending it to the package fallback.
func TestVoiceCache_FetchKeepsCallerDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cannedVoices())
	}))
	defer srv.Close()

	tr := &deadlineCapturingTransport{inner: http.DefaultTransport}
	c := NewVoiceCache(0, &http.Client{Transport: tr, Timeout: 5 * time.Second}, nil)
	c.url = srv.URL

	// Caller-supplied deadline. fetch must NOT extend or shorten this.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	callerDeadline, _ := ctx.Deadline()

	if _, err := c.List(ctx); err != nil {
		t.Fatalf("List: unexpected error: %v", err)
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.ok {
		t.Fatal("expected outgoing request context to carry a deadline")
	}
	// The deadline observed must equal (within scheduling jitter) the caller
	// deadline — not the package fallback (10s) further out.
	if tr.deadline.After(callerDeadline.Add(50 * time.Millisecond)) {
		t.Errorf("fetch overrode caller deadline: caller=%v outgoing=%v", callerDeadline, tr.deadline)
	}
}

// TestVoiceCache_ListWrapsFetchErrorWithLoadVoiceCatalogPrefix verifies the
// provider-facing error path: empty cache + upstream failure → wrapped error
// whose message includes "edge: fetch voices". The provider's Synthesize
// further wraps this as "edge: load voice catalog: ..." (asserted in
// provider_test.go) — here we confirm the cache layer's contribution.
func TestVoiceCache_ListWrapsFetchErrorWithEdgePrefix(t *testing.T) {
	c, srv := newCacheWithServer(t, 0, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := c.List(context.Background())
	if err == nil {
		t.Fatal("List: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "edge: fetch voices") {
		t.Errorf("error = %q, want to contain %q", err.Error(), "edge: fetch voices")
	}
}
