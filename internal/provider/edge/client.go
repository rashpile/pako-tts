// This file contains the WebSocket client that talks to the reverse-engineered
// Edge TTS endpoint. The protocol carries two text frames on the way out
// (config + SSML) and a stream of binary frames on the way back (each frame is
// a 2-byte big-endian header length, header text, then audio bytes) followed
// by a `Path:turn.end` text frame signaling completion.
//
// Stability caveat: this endpoint is undocumented and used by the production
// Edge browser. Microsoft may change framing, rotate the TrustedClientToken,
// or alter the Sec-MS-GEC algorithm at any time. The constants and helpers
// here are mirrored from the working POC under scripts/edge-poc/ (preserved in
// git history).

package edge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	// trustedClientToken is the static auth token MS embeds in the Edge browser
	// binary. Reverse-engineered from the production Edge build; subject to
	// rotation by Microsoft at any time. Lives here alongside the WSS dial /
	// Sec-MS-GEC token generator that consume it; voices.go uses it via the
	// shared package scope.
	trustedClientToken = "6A5AA1D4EAFF4E9FB37E23D68491D6F4"

	// wssURLBase is the base WebSocket URL. ConnectionId, Sec-MS-GEC and
	// Sec-MS-GEC-Version query parameters are appended per request.
	wssURLBase = "wss://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1?TrustedClientToken=" + trustedClientToken

	// originHeader is the Origin header value required by the upstream service.
	// Without it (or with a different value), the WSS handshake is rejected.
	originHeader = "chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold"

	// chromiumFullVersion is the Chromium release Edge claims to be built on.
	// Used to compose both the User-Agent and the Sec-MS-GEC-Version header.
	chromiumFullVersion = "143.0.3650.75"

	// userAgentHeader is the User-Agent string the upstream service expects.
	// Deviating risks the handshake being rejected.
	userAgentHeader = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromiumFullVersion + " Safari/537.36 Edg/" + chromiumFullVersion

	// secMSGECVersion is the value sent in the Sec-MS-GEC-Version query param.
	secMSGECVersion = "1-" + chromiumFullVersion

	// outputFormat is the only audio format we request. Edge ships MP3 natively
	// at 24 kHz / 48 kbps / mono so no transcoding is required.
	outputFormat = "audio-24khz-48kbitrate-mono-mp3"

	// winEpochSeconds is the offset between the Windows file time epoch
	// (1601-01-01) and the Unix epoch (1970-01-01), in seconds.
	winEpochSeconds = 11644473600

	// ticksPerSecond is the number of 100-nanosecond ticks per second used by
	// the Windows file time representation that the Sec-MS-GEC algorithm needs.
	ticksPerSecond = 10000000

	// secMSGECInterval is the 5-minute boundary the token is rounded down to,
	// per the rany2/edge-tts reference implementation.
	secMSGECInterval = 300

	// connectionIDBytes is the entropy used when generating the ConnectionId
	// query parameter (32-char hex string).
	connectionIDBytes = 16

	// requestIDBytes is the entropy used when generating the X-RequestId
	// header (32-char hex string).
	requestIDBytes = 16
)

// timeNow is the clock used by generateSecMSGEC. Overridable from tests if a
// deterministic token is ever required; production code path is unaffected.
var timeNow = time.Now

// Client speaks the Edge TTS WSS protocol. A single Client is safe for
// concurrent use — each Synthesize call dials a fresh connection.
type Client struct {
	// url is the WSS base URL (without the per-request query parameters).
	// Production code uses wssURLBase; tests inject an http:// URL pointing at
	// an httptest.Server upgraded with websocket.Accept.
	url string
	// httpHeader is the set of headers attached to every dial. It always
	// carries Origin and User-Agent; tests rely on these reaching the server.
	httpHeader http.Header
}

// NewClient returns a Client wired to the production Edge TTS WSS endpoint.
func NewClient() *Client {
	return newClient(wssURLBase)
}

// newClient constructs a Client pointed at the supplied URL. Package-internal
// so client_test.go can point the client at an httptest.Server.
func newClient(baseURL string) *Client {
	hdr := http.Header{}
	hdr.Set("Origin", originHeader)
	hdr.Set("User-Agent", userAgentHeader)
	return &Client{url: baseURL, httpHeader: hdr}
}

// Synthesize dials the WSS endpoint, sends the config + SSML messages and
// returns the concatenated MP3 audio. The returned bytes are exactly the
// payloads of the binary frames (header offset stripped) appended in arrival
// order — Edge sends them already encoded as MP3, so no further processing is
// needed.
//
// The caller is responsible for SSML construction (see ssml.go). Errors from
// the network layer, parse errors and context cancellation are wrapped so they
// surface usefully through the provider/handler error path.
func (c *Client) Synthesize(ctx context.Context, ssml string) (audio []byte, err error) {
	connID, err := randomHex(connectionIDBytes)
	if err != nil {
		return nil, fmt.Errorf("edge: generate connection id: %w", err)
	}
	reqID, err := randomHex(requestIDBytes)
	if err != nil {
		return nil, fmt.Errorf("edge: generate request id: %w", err)
	}

	dialURL, err := appendQueryParams(c.url,
		"ConnectionId", connID,
		"Sec-MS-GEC", generateSecMSGEC(),
		"Sec-MS-GEC-Version", secMSGECVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("edge: build dial url: %w", err)
	}

	conn, _, err := websocket.Dial(ctx, dialURL, &websocket.DialOptions{HTTPHeader: c.httpHeader})
	if err != nil {
		return nil, fmt.Errorf("edge: wss dial: %w", err)
	}
	// Use a named return error so the deferred close can pick the right status
	// code based on the final outcome — Normal on success, InternalError on
	// failure. coder/websocket.Close is idempotent, so a double-close is a
	// no-op if the success path already closed gracefully.
	defer func() {
		if err == nil {
			_ = conn.Close(websocket.StatusNormalClosure, "done")
			return
		}
		_ = conn.Close(websocket.StatusInternalError, "bye")
	}()
	// Audio frames routinely exceed the 32 KiB default read limit.
	conn.SetReadLimit(-1)

	configBody := fmt.Sprintf(`{"context":{"synthesis":{"audio":{"metadataoptions":{"sentenceBoundaryEnabled":"false","wordBoundaryEnabled":"false"},"outputFormat":%q}}}}`, outputFormat)
	if err = conn.Write(ctx, websocket.MessageText,
		[]byte(buildTextMsg(reqID, "speech.config", "application/json; charset=utf-8", configBody))); err != nil {
		return nil, fmt.Errorf("edge: send config: %w", err)
	}

	if err = conn.Write(ctx, websocket.MessageText,
		[]byte(buildTextMsg(reqID, "ssml", "application/ssml+xml", ssml))); err != nil {
		return nil, fmt.Errorf("edge: send ssml: %w", err)
	}

	audio, err = readSynthesis(ctx, conn)
	return audio, err
}

// readSynthesis pulls frames off the WebSocket connection until a Path:turn.end
// text frame arrives. Binary frames are parsed for their header offset and the
// remaining audio bytes are appended to the output buffer.
//
// Errors surface for:
//   - any read error (network, malformed frame, server-side close)
//   - context cancellation (wrapped so errors.Is(err, context.Canceled) works)
//   - turn.end arriving before any audio
//   - malformed binary frames whose header length exceeds the payload
func readSynthesis(ctx context.Context, conn *websocket.Conn) ([]byte, error) {
	var audio []byte
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			// coder/websocket.Read wraps the active context error itself when
			// the read was canceled by context, so we don't need to override.
			// If err is a non-context cause (server abort, frame parse error)
			// we preserve it verbatim so the caller can diagnose properly even
			// when an upstream ctx is concurrently canceled.
			return nil, fmt.Errorf("edge: read frame: %w", err)
		}
		switch typ {
		case websocket.MessageText:
			path := headerValue(string(data), "Path")
			if path == "turn.end" {
				if len(audio) == 0 {
					return nil, errors.New("edge: no audio frames received before turn.end")
				}
				return audio, nil
			}
			// turn.start, response, audio.metadata and any unknown paths are
			// informational — we ignore them and keep reading.
		case websocket.MessageBinary:
			chunk, err := parseBinaryFrame(data)
			if err != nil {
				return nil, fmt.Errorf("edge: %w", err)
			}
			audio = append(audio, chunk...)
		}
	}
}

// parseBinaryFrame strips the 2-byte big-endian header offset and the header
// text, returning the trailing audio bytes. Frames whose declared header
// length exceeds the payload are rejected as malformed.
func parseBinaryFrame(data []byte) ([]byte, error) {
	if len(data) < 2 {
		return nil, fmt.Errorf("binary frame too short (%d bytes)", len(data))
	}
	hdrLen := int(binary.BigEndian.Uint16(data[:2]))
	if 2+hdrLen > len(data) {
		return nil, fmt.Errorf("binary frame header length %d exceeds frame size %d", hdrLen, len(data))
	}
	return data[2+hdrLen:], nil
}

// appendQueryParams appends a list of key/value pairs to a URL's query string
// using net/url so the result is always well-formed (correct separator,
// percent-encoded values) regardless of whether the URL already has a query.
//
// kv must have an even number of elements (key, value, key, value, ...). An
// odd-length call is a programmer error and the trailing key is dropped.
func appendQueryParams(base string, kv ...string) (string, error) {
	if len(kv) == 0 {
		return base, nil
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// buildTextMsg constructs an MS-framed text payload: a series of CRLF-delimited
// header lines, a blank line, then the body. Timestamp is RFC3339-ish UTC with
// millisecond precision and the trailing "Z" required by the upstream parser.
func buildTextMsg(reqID, path, contentType, body string) string {
	ts := timeNow().UTC().Format("2006-01-02T15:04:05.000Z")
	return fmt.Sprintf("X-RequestId:%s\r\nContent-Type:%s\r\nX-Timestamp:%s\r\nPath:%s\r\n\r\n%s",
		reqID, contentType, ts, path, body)
}

// headerValue extracts the value of a header field from an MS-framed text
// payload. Header lines are CRLF-delimited and a blank line separates headers
// from the body. Lookup is case-insensitive on the header name.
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

// generateSecMSGEC reproduces the Sec-MS-GEC token Microsoft requires on the
// WSS handshake. Algorithm (ported from github.com/rany2/edge-tts):
//   - take the current UTC time as Windows file time (100-ns ticks since
//     1601-01-01)
//   - round down to the nearest 5-minute boundary
//   - concatenate the ticks (decimal) with the trusted client token
//   - SHA-256 the result and return the digest as uppercase hex
//
// Microsoft validates this token server-side; without it the handshake returns
// HTTP 403.
func generateSecMSGEC() string {
	nowSec := timeNow().UTC().Unix() + winEpochSeconds
	nowSec -= nowSec % secMSGECInterval
	ticks := nowSec * ticksPerSecond
	payload := fmt.Sprintf("%d%s", ticks, trustedClientToken)
	sum := sha256.Sum256([]byte(payload))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// randomHex returns a hex-encoded random string of 2*nBytes characters.
func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
