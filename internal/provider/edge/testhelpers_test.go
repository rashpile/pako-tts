package edge

import (
	"sync"
	"time"

	"github.com/pako-tts/server/internal/domain"
)

// cannedVoices is the upstream-shape JSON fixture (edgeVoice) used by the
// voices-cache tests that round-trip through an httptest.Server. Covers three
// distinct locales plus the FriendlyName-empty fallback case.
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

// cachedVoices is the post-mapping domain.Voice fixture used by provider
// tests that seed a pre-populated cache. Mirrors the three locales emitted by
// cannedVoices() so both fixtures stay in sync.
func cachedVoices() []domain.Voice {
	return []domain.Voice{
		{VoiceID: "en-US-AriaNeural", Provider: providerName, Language: "en-US", Gender: "Female"},
		{VoiceID: "de-DE-KatjaNeural", Provider: providerName, Language: "de-DE", Gender: "Female"},
		{VoiceID: "ja-JP-NanamiNeural", Provider: providerName, Language: "ja-JP", Gender: "Female"},
	}
}

// testClock is a deterministic clock used by tests that exercise TTL or
// availability-window logic. The package-level timeNow variable (declared in
// client.go) is swapped in via overrideTimeNow so production code paths can be
// tested without time.Sleep.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(start time.Time) *testClock {
	return &testClock{now: start}
}

// Now returns the current fake time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the fake clock forward by d.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// overrideTimeNow installs fn as the package-level clock used by isFresh,
// IsAvailable, etc. Returns a restore function the caller must defer to put
// the original time.Now back in place.
func overrideTimeNow(fn func() time.Time) func() {
	prev := timeNow
	timeNow = fn
	return func() { timeNow = prev }
}
