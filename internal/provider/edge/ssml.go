// This file builds the SSML payload sent to the reverse-engineered Edge TTS
// WebSocket endpoint. Edge accepts standard SSML wrapped in <speak><voice>
// with a <prosody rate="±N%"> envelope. Only Speed from VoiceSettings is
// honored — all other fields are silently ignored (matches the dumb
// pass-through pattern used by the existing providers).

package edge

import (
	"fmt"
	"strings"
)

const (
	// minRatePct/maxRatePct are the bounds Edge accepts for prosody rate.
	// Values outside this range are clamped silently.
	minRatePct = -100
	maxRatePct = 200

	// defaultPitch is the fixed pitch value emitted in every <prosody> tag.
	// VoiceSettings does not expose a pitch knob today, so the SSML envelope
	// always declares the neutral "no shift" value — pulling it into a named
	// constant keeps the template free of magic strings.
	defaultPitch = "+0Hz"
)

// BuildSSML produces the SSML body that gets sent to the Edge TTS WSS endpoint
// as the second text frame (Path:ssml).
//
// voiceID is the Edge voice ShortName (e.g. "en-US-AriaNeural"). The locale
// prefix ("en-US") is extracted and emitted as xml:lang on the <speak> tag.
// text is XML-escaped for the five reserved entities (& < > " ').
// speed is the VoiceSettings.Speed pointer — nil or 1.0 maps to "+0%".
//
// The returned string mirrors what the Edge browser sends; deviating from
// this shape risks the upstream service rejecting the request.
func BuildSSML(voiceID, text string, speed *float64) string {
	lang := localeFromVoice(voiceID)
	rate := formatRate(speed)
	return fmt.Sprintf(
		`<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang=%q><voice name=%q><prosody rate=%q pitch=%q>%s</prosody></voice></speak>`,
		lang, voiceID, rate, defaultPitch, escapeXML(text),
	)
}

// formatRate maps a VoiceSettings.Speed pointer to the SSML prosody rate
// string Edge expects. nil or 1.0 → "+0%". Values are clamped to the
// [minRatePct, maxRatePct] window.
func formatRate(speed *float64) string {
	if speed == nil {
		return "+0%"
	}
	var pct int
	if *speed >= 1.0 {
		pct = int((*speed - 1.0) * 100)
	} else {
		pct = -int((1.0 - *speed) * 100)
	}
	if pct > maxRatePct {
		pct = maxRatePct
	}
	if pct < minRatePct {
		pct = minRatePct
	}
	if pct >= 0 {
		return fmt.Sprintf("+%d%%", pct)
	}
	return fmt.Sprintf("%d%%", pct) // negative number already carries the '-' sign
}

// localeFromVoice extracts the locale prefix (e.g. "en-US") from an Edge
// voice ShortName like "en-US-AriaNeural". Falls back to "en-US" for inputs
// that don't match the expected lang-REGION-Voice shape.
func localeFromVoice(voiceID string) string {
	parts := strings.Split(voiceID, "-")
	if len(parts) >= 2 {
		return parts[0] + "-" + parts[1]
	}
	return "en-US"
}

// escapeXML replaces the five XML reserved characters with their entity
// references. We hand-roll this rather than calling xml.EscapeText because
// the standard helper writes to an io.Writer and our payload is small enough
// that a single pass over the string is simpler and easier to test.
func escapeXML(s string) string {
	// Fast path: nothing to escape.
	if !strings.ContainsAny(s, `&<>"'`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
