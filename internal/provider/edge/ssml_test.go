package edge

import (
	"strings"
	"testing"
)

func float64Ptr(v float64) *float64 { return &v }

func TestFormatRate(t *testing.T) {
	tests := []struct {
		name  string
		speed *float64
		want  string
	}{
		{"nil settings", nil, "+0%"},
		{"speed 1.0", float64Ptr(1.0), "+0%"},
		{"speed 1.5", float64Ptr(1.5), "+50%"},
		{"speed 0.5", float64Ptr(0.5), "-50%"},
		{"speed 3.0 clamped to +200%", float64Ptr(3.0), "+200%"},
		{"speed 0.0 clamped to -100%", float64Ptr(0.0), "-100%"},
		{"speed 2.0", float64Ptr(2.0), "+100%"},
		{"speed 0.7", float64Ptr(0.7), "-30%"},
		{"speed 5.0 clamped to +200%", float64Ptr(5.0), "+200%"},
		{"negative speed clamped to -100%", float64Ptr(-0.5), "-100%"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatRate(tc.speed)
			if got != tc.want {
				t.Errorf("formatRate(%v) = %q, want %q", tc.speed, got, tc.want)
			}
		})
	}
}

func TestLocaleFromVoice(t *testing.T) {
	tests := []struct {
		voice string
		want  string
	}{
		{"en-US-AriaNeural", "en-US"},
		{"de-DE-KatjaNeural", "de-DE"},
		{"zh-CN-XiaoxiaoNeural", "zh-CN"},
		{"badinput", "en-US"},
		{"", "en-US"},
	}
	for _, tc := range tests {
		t.Run(tc.voice, func(t *testing.T) {
			got := localeFromVoice(tc.voice)
			if got != tc.want {
				t.Errorf("localeFromVoice(%q) = %q, want %q", tc.voice, got, tc.want)
			}
		})
	}
}

func TestEscapeXML(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"no special chars", "hello world", "hello world"},
		{"ampersand", "a & b", "a &amp; b"},
		{"less-than", "1 < 2", "1 &lt; 2"},
		{"greater-than", "2 > 1", "2 &gt; 1"},
		{"double quote", `say "hi"`, "say &quot;hi&quot;"},
		{"apostrophe", "it's", "it&apos;s"},
		{"all five", `& < > " '`, "&amp; &lt; &gt; &quot; &apos;"},
		{"unicode preserved", "héllo 世界 & co", "héllo 世界 &amp; co"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := escapeXML(tc.in)
			if got != tc.want {
				t.Errorf("escapeXML(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildSSML(t *testing.T) {
	t.Run("nil speed produces +0%", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", "Hello world", nil)
		want := `<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="en-US"><voice name="en-US-AriaNeural"><prosody rate="+0%" pitch="+0Hz">Hello world</prosody></voice></speak>`
		if got != want {
			t.Errorf("BuildSSML mismatch:\n got: %s\nwant: %s", got, want)
		}
	})

	t.Run("speed 1.0 produces +0%", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", "Hi", float64Ptr(1.0))
		want := `<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="en-US"><voice name="en-US-AriaNeural"><prosody rate="+0%" pitch="+0Hz">Hi</prosody></voice></speak>`
		if got != want {
			t.Errorf("BuildSSML mismatch:\n got: %s\nwant: %s", got, want)
		}
	})

	t.Run("speed 1.5 produces +50%", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", "Hi", float64Ptr(1.5))
		if !strings.Contains(got, `rate="+50%"`) {
			t.Errorf("BuildSSML missing rate=+50%%: %s", got)
		}
	})

	t.Run("speed 0.5 produces -50%", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", "Hi", float64Ptr(0.5))
		if !strings.Contains(got, `rate="-50%"`) {
			t.Errorf("BuildSSML missing rate=-50%%: %s", got)
		}
	})

	t.Run("speed 3.0 clamped to +200%", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", "Hi", float64Ptr(3.0))
		if !strings.Contains(got, `rate="+200%"`) {
			t.Errorf("BuildSSML missing rate=+200%%: %s", got)
		}
	})

	t.Run("speed 0.0 clamped to -100%", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", "Hi", float64Ptr(0.0))
		if !strings.Contains(got, `rate="-100%"`) {
			t.Errorf("BuildSSML missing rate=-100%%: %s", got)
		}
	})

	t.Run("locale derived from voice ID", func(t *testing.T) {
		got := BuildSSML("de-DE-KatjaNeural", "Hallo", nil)
		want := `<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="de-DE"><voice name="de-DE-KatjaNeural"><prosody rate="+0%" pitch="+0Hz">Hallo</prosody></voice></speak>`
		if got != want {
			t.Errorf("BuildSSML mismatch:\n got: %s\nwant: %s", got, want)
		}
	})

	t.Run("xml special chars escaped", func(t *testing.T) {
		got := BuildSSML("en-US-AriaNeural", `& < > " '`, nil)
		want := `<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="en-US"><voice name="en-US-AriaNeural"><prosody rate="+0%" pitch="+0Hz">&amp; &lt; &gt; &quot; &apos;</prosody></voice></speak>`
		if got != want {
			t.Errorf("BuildSSML mismatch:\n got: %s\nwant: %s", got, want)
		}
	})
}
