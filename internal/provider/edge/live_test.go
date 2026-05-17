//go:build live

package edge

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/pako-tts/server/internal/domain"
)

// TestLive_Synthesize hits the real Microsoft Edge Read Aloud upstream and
// performs an end-to-end synthesis. Guarded by the `live` build tag so it does
// not run during normal `make test`. Invoke with:
//
//	go test -tags=live ./internal/provider/edge/ -v -run TestLive
//
// Skipped automatically if the network probe fails — keeps CI green when the
// upstream is briefly unreachable, but surfaces real regressions when run
// manually.
func TestLive_Synthesize(t *testing.T) {
	p := NewProvider("", 0, 4, false)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	voices, err := p.ListVoices(ctx)
	if err != nil {
		t.Fatalf("ListVoices: %v", err)
	}
	if len(voices) <= 100 {
		t.Fatalf("expected >100 voices from upstream catalog, got %d", len(voices))
	}

	res, err := p.Synthesize(ctx, &domain.SynthesisRequest{
		Text:         "Hello world from Edge TTS",
		VoiceID:      "en-US-AriaNeural",
		OutputFormat: "mp3",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if res == nil {
		t.Fatal("Synthesize returned nil result")
	}
	if res.ContentType != "audio/mpeg" {
		t.Errorf("ContentType = %q, want %q", res.ContentType, "audio/mpeg")
	}

	audio, err := io.ReadAll(res.Audio)
	if err != nil {
		t.Fatalf("read audio: %v", err)
	}
	if len(audio) == 0 {
		t.Fatal("expected non-zero MP3 audio bytes")
	}
	if int64(len(audio)) != res.SizeBytes {
		t.Errorf("SizeBytes = %d, but read %d bytes", res.SizeBytes, len(audio))
	}
	if len(audio) < 1000 {
		t.Errorf("MP3 byte length looks suspiciously small: %d", len(audio))
	}

	// Optional MP3 magic-byte sanity check. Edge TTS returns either an ID3
	// tag prefix or a raw MPEG sync word — both are valid MP3 starts.
	hasID3 := bytes.HasPrefix(audio, []byte("ID3"))
	hasMPEGSync := len(audio) >= 2 && audio[0] == 0xFF && (audio[1]&0xE0) == 0xE0
	if !hasID3 && !hasMPEGSync {
		t.Errorf("MP3 magic byte check failed: first 4 bytes = % x", audio[:4])
	}
}

// TestLive_ListVoices asserts the upstream catalog includes the well-known
// en-US-AriaNeural voice — a stable canary for the voices endpoint contract.
func TestLive_ListVoices(t *testing.T) {
	p := NewProvider("", 0, 4, false)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	voices, err := p.ListVoices(ctx)
	if err != nil {
		t.Fatalf("ListVoices: %v", err)
	}

	found := false
	for _, v := range voices {
		if v.VoiceID == "en-US-AriaNeural" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected catalog to contain en-US-AriaNeural; got %d voices", len(voices))
	}
}
