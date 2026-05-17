// Throwaway POC for the Edge TTS reverse-engineered WSS protocol.
// Deleted in Task 10 of the edge-tts-provider plan; preserved in git history.
//
// Run with: go run ./scripts/edge-poc/
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	trustedClientToken  = "6A5AA1D4EAFF4E9FB37E23D68491D6F4"
	wssURLBase          = "wss://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1?TrustedClientToken=" + trustedClientToken
	voicesURL           = "https://speech.platform.bing.com/consumer/speech/synthesize/readaloud/voices/list?trustedclienttoken=" + trustedClientToken
	originHdr           = "chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold"
	chromiumFullVersion = "143.0.3650.75"
	userAgentHdr        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromiumFullVersion + " Safari/537.36 Edg/" + chromiumFullVersion
	secMSGECVersion     = "1-" + chromiumFullVersion
	outputFormat        = "audio-24khz-48kbitrate-mono-mp3"
	winEpochSeconds     = 11644473600 // seconds between 1601-01-01 and 1970-01-01
	ticksPerSecond      = 10000000    // 100-ns ticks per second
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Fetch voices list and print first 3.
	if err := dumpVoices(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "voices fetch failed: %v\n", err)
		os.Exit(1)
	}

	// 2. Synthesize "Hello world" via WSS.
	mp3, err := synthesize(ctx, "en-US-AriaNeural", "Hello world")
	if err != nil {
		fmt.Fprintf(os.Stderr, "synthesize failed: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile("out.mp3", mp3, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write out.mp3 failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\nwrote out.mp3 (%d bytes)\n", len(mp3))
}

func dumpVoices(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, voicesURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgentHdr)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("voices HTTP %d", resp.StatusCode)
	}
	var voices []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&voices); err != nil {
		return err
	}
	fmt.Printf("voices: %d total\n", len(voices))
	for i, v := range voices {
		if i >= 3 {
			break
		}
		fmt.Printf("  [%d] %s (%s, %s)\n", i, v["ShortName"], v["Locale"], v["Gender"])
	}
	return nil
}

func synthesize(ctx context.Context, voiceID, text string) ([]byte, error) {
	hdr := http.Header{}
	hdr.Set("Origin", originHdr)
	hdr.Set("User-Agent", userAgentHdr)
	connID := randomHex(16)
	wssURL := fmt.Sprintf("%s&ConnectionId=%s&Sec-MS-GEC=%s&Sec-MS-GEC-Version=%s",
		wssURLBase, connID, generateSecMSGEC(), secMSGECVersion)
	conn, _, err := websocket.Dial(ctx, wssURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, fmt.Errorf("wss dial: %w", err)
	}
	defer func() { _ = conn.Close(websocket.StatusInternalError, "bye") }()
	conn.SetReadLimit(-1) // audio frames may exceed 32KiB default

	reqID := randomHex(16)

	// Config message.
	configBody := fmt.Sprintf(`{"context":{"synthesis":{"audio":{"metadataoptions":{"sentenceBoundaryEnabled":"false","wordBoundaryEnabled":"false"},"outputFormat":%q}}}}`, outputFormat)
	configMsg := buildTextMsg(reqID, "speech.config", "application/json; charset=utf-8", configBody)
	if err := conn.Write(ctx, websocket.MessageText, []byte(configMsg)); err != nil {
		return nil, fmt.Errorf("send config: %w", err)
	}

	// SSML message.
	ssml := fmt.Sprintf(`<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="en-US"><voice name=%q><prosody rate="+0%%" pitch="+0Hz">%s</prosody></voice></speak>`, voiceID, text)
	ssmlMsg := buildTextMsg(reqID, "ssml", "application/ssml+xml", ssml)
	if err := conn.Write(ctx, websocket.MessageText, []byte(ssmlMsg)); err != nil {
		return nil, fmt.Errorf("send ssml: %w", err)
	}

	// Read frames until turn.end.
	var audio []byte
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("read frame: %w", err)
		}
		switch typ {
		case websocket.MessageText:
			body := string(data)
			path := headerValue(body, "Path")
			fmt.Printf("text frame Path=%s\n", path)
			if path == "turn.end" {
				if len(audio) == 0 {
					return nil, fmt.Errorf("turn.end without audio")
				}
				return audio, nil
			}
		case websocket.MessageBinary:
			if len(data) < 2 {
				return nil, fmt.Errorf("binary frame too short")
			}
			hdrLen := int(binary.BigEndian.Uint16(data[:2]))
			if 2+hdrLen > len(data) {
				return nil, fmt.Errorf("binary frame header length %d exceeds frame size %d", hdrLen, len(data))
			}
			audio = append(audio, data[2+hdrLen:]...)
		}
	}
}

func buildTextMsg(reqID, path, contentType, body string) string {
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	return fmt.Sprintf("X-RequestId:%s\r\nContent-Type:%s\r\nX-Timestamp:%s\r\nPath:%s\r\n\r\n%s", reqID, contentType, ts, path, body)
}

func headerValue(frame, key string) string {
	idx := strings.Index(frame, "\r\n\r\n")
	if idx < 0 {
		idx = len(frame)
	}
	for _, line := range strings.Split(frame[:idx], "\r\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(k, key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// generateSecMSGEC produces the Sec-MS-GEC token MS requires on the WSS handshake.
// Algorithm (per github.com/rany2/edge-tts): take current UTC time as Windows file time
// (100-ns ticks since 1601-01-01), round down to a 5-minute boundary, concatenate with
// the trusted client token, SHA-256 hash the result, return uppercase hex.
func generateSecMSGEC() string {
	nowSec := time.Now().UTC().Unix() + winEpochSeconds
	nowSec -= nowSec % 300 // round down to 5-minute interval
	ticks := nowSec * ticksPerSecond
	payload := fmt.Sprintf("%d%s", ticks, trustedClientToken)
	sum := sha256.Sum256([]byte(payload))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
