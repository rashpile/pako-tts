package edge

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// frame is a single websocket frame the test server will write back to the
// client. Setting binary=true makes it a MessageBinary frame, otherwise it is
// MessageText.
type frame struct {
	binary bool
	data   []byte
}

// binaryAudioFrame builds a properly-framed binary audio payload: 2-byte
// big-endian header length, then the header text, then the audio bytes.
func binaryAudioFrame(header string, audio []byte) []byte {
	out := make([]byte, 2+len(header)+len(audio))
	binary.BigEndian.PutUint16(out[:2], uint16(len(header)))
	copy(out[2:2+len(header)], header)
	copy(out[2+len(header):], audio)
	return out
}

// textFrame builds a minimal MS-framed text payload with only the Path header
// set — enough to drive the read loop's switch on Path.
func textFrame(path string) []byte {
	return []byte(fmt.Sprintf("X-RequestId:test\r\nContent-Type:text/plain\r\nX-Timestamp:2024-01-01T00:00:00.000Z\r\nPath:%s\r\n\r\n{}", path))
}

// serverScript controls the test server's behavior.
//
// recordedHeaders captures the HTTP headers from the upgrade request — the
// happy-path test uses it to assert Origin/User-Agent reach the server.
// receivedFrames captures every frame the client wrote (config + ssml).
// reply lists the frames the server will send back, in order.
// closeAfterReply, if true, closes the connection abruptly after replying
// instead of waiting for the client to close.
// pauseBeforeReply lets the server hold off before sending any frames so the
// context-cancel test has a window in which to cancel.
// readyForCancel, if non-nil, is closed by the server once it has read the
// client's outbound frames — used by the context-cancel test to synchronize
// "cancel only after Read is parked" instead of relying on time.Sleep.
type serverScript struct {
	mu               sync.Mutex
	recordedHeaders  http.Header
	receivedFrames   [][]byte
	reply            []frame
	closeAfterReply  bool
	pauseBeforeReply time.Duration
	readyForCancel   chan struct{}
}

// newTestServer spins up an httptest.Server whose handler accepts a single
// WebSocket connection, reads the client's frames (best-effort, until error),
// then writes the scripted reply frames in order.
func newTestServer(t *testing.T, script *serverScript) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		script.mu.Lock()
		script.recordedHeaders = r.Header.Clone()
		script.mu.Unlock()

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true, // tests don't run the origin check
		})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		// Use a fresh background context so cancellation on the client side
		// doesn't tear down our reader prematurely — we want the test to be
		// able to observe what the server saw before the cancel landed.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.SetReadLimit(-1)

		// Read the two outbound frames (config + ssml). Stop on any error.
		for i := 0; i < 2; i++ {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				break
			}
			script.mu.Lock()
			script.receivedFrames = append(script.receivedFrames, data)
			script.mu.Unlock()
		}

		// Signal that the server has consumed the client's outbound frames —
		// callers waiting on this channel know the client is now parked on
		// its next Read and is safe to cancel without racing the dial.
		if script.readyForCancel != nil {
			close(script.readyForCancel)
		}

		if script.pauseBeforeReply > 0 {
			select {
			case <-time.After(script.pauseBeforeReply):
			case <-ctx.Done():
				return
			}
		}

		for _, f := range script.reply {
			typ := websocket.MessageText
			if f.binary {
				typ = websocket.MessageBinary
			}
			if werr := conn.Write(ctx, typ, f.data); werr != nil {
				return
			}
		}

		if script.closeAfterReply {
			_ = conn.CloseNow()
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
}

// newClientFor wires a fresh Client at the test server's URL. httptest gives
// us an http:// URL; coder/websocket Dial accepts that and upgrades it.
func newClientFor(srv *httptest.Server) *Client {
	return newClient(srv.URL)
}

func TestClient_SynthesizeHappyPath(t *testing.T) {
	audio1 := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	audio2 := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	script := &serverScript{
		reply: []frame{
			{data: textFrame("turn.start")},
			{binary: true, data: binaryAudioFrame("X-RequestId:test\r\nPath:audio\r\n\r\n", audio1)},
			{binary: true, data: binaryAudioFrame("X-RequestId:test\r\nPath:audio\r\n\r\n", audio2)},
			{data: textFrame("turn.end")},
		},
	}
	srv := newTestServer(t, script)
	defer srv.Close()

	got, err := newClientFor(srv).Synthesize(context.Background(), "<speak>hi</speak>")
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	want := append(append([]byte{}, audio1...), audio2...)
	if string(got) != string(want) {
		t.Errorf("audio mismatch:\n got: %x\nwant: %x", got, want)
	}

	// Assert the upstream-required headers reached the server. Guards against
	// regressions — Microsoft rejects the WSS handshake without these.
	script.mu.Lock()
	defer script.mu.Unlock()
	if got, want := script.recordedHeaders.Get("Origin"), originHeader; got != want {
		t.Errorf("Origin header: got %q, want %q", got, want)
	}
	if got, want := script.recordedHeaders.Get("User-Agent"), userAgentHeader; got != want {
		t.Errorf("User-Agent header: got %q, want %q", got, want)
	}

	// Sanity-check the framing of the outbound frames: config first, ssml second.
	if len(script.receivedFrames) != 2 {
		t.Fatalf("server received %d frames, want 2", len(script.receivedFrames))
	}
	configPath := headerValue(string(script.receivedFrames[0]), "Path")
	if configPath != "speech.config" {
		t.Errorf("frame[0] Path = %q, want %q", configPath, "speech.config")
	}
	ssmlPath := headerValue(string(script.receivedFrames[1]), "Path")
	if ssmlPath != "ssml" {
		t.Errorf("frame[1] Path = %q, want %q", ssmlPath, "ssml")
	}
	if !strings.Contains(string(script.receivedFrames[1]), "<speak>hi</speak>") {
		t.Errorf("frame[1] body missing SSML: %s", script.receivedFrames[1])
	}
}

func TestClient_TurnEndWithoutAudio(t *testing.T) {
	script := &serverScript{
		reply: []frame{
			{data: textFrame("turn.start")},
			{data: textFrame("turn.end")},
		},
	}
	srv := newTestServer(t, script)
	defer srv.Close()

	_, err := newClientFor(srv).Synthesize(context.Background(), "<speak/>")
	if err == nil {
		t.Fatal("Synthesize: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "turn.end") {
		t.Errorf("error = %q, want substring %q", err.Error(), "turn.end")
	}
}

func TestClient_ContextCancelMidRead(t *testing.T) {
	// Server signals via readyForCancel once it has consumed both outbound
	// frames — at that point the client is guaranteed to be parked on its
	// next Read, so cancelling the context is race-free (no time.Sleep
	// against dial latency, which previously made this test flaky under CI
	// load).
	script := &serverScript{
		pauseBeforeReply: 5 * time.Second, // server holds reply long after cancel lands
		reply:            []frame{{data: textFrame("turn.end")}},
		readyForCancel:   make(chan struct{}),
	}
	srv := newTestServer(t, script)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-script.readyForCancel
		cancel()
	}()

	_, err := newClientFor(srv).Synthesize(ctx, "<speak/>")
	if err == nil {
		t.Fatal("Synthesize: expected error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want errors.Is(err, context.Canceled)", err)
	}
}

func TestClient_MalformedBinaryFrame(t *testing.T) {
	// Header length declares 100 bytes but the frame payload (excluding the
	// 2-byte length prefix) only has 4 — must be rejected as malformed.
	bad := make([]byte, 6)
	binary.BigEndian.PutUint16(bad[:2], 100)
	copy(bad[2:], []byte{0x01, 0x02, 0x03, 0x04})

	script := &serverScript{
		reply: []frame{
			{data: textFrame("turn.start")},
			{binary: true, data: bad},
		},
	}
	srv := newTestServer(t, script)
	defer srv.Close()

	_, err := newClientFor(srv).Synthesize(context.Background(), "<speak/>")
	if err == nil {
		t.Fatal("Synthesize: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "header length") {
		t.Errorf("error = %q, want substring %q", err.Error(), "header length")
	}
}

func TestClient_UnknownPathInterleaved(t *testing.T) {
	audio := []byte{0xAA, 0xBB, 0xCC}
	script := &serverScript{
		reply: []frame{
			{data: textFrame("turn.start")},
			{data: textFrame("audio.metadata")},       // ignored
			{data: textFrame("response")},             // ignored
			{data: textFrame("something.unexpected")}, // ignored
			{binary: true, data: binaryAudioFrame("X-RequestId:test\r\nPath:audio\r\n\r\n", audio)},
			{data: textFrame("turn.end")},
		},
	}
	srv := newTestServer(t, script)
	defer srv.Close()

	got, err := newClientFor(srv).Synthesize(context.Background(), "<speak/>")
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if string(got) != string(audio) {
		t.Errorf("audio = %x, want %x", got, audio)
	}
}

func TestClient_ServerClosesWithoutTurnEnd(t *testing.T) {
	audio := []byte{0xAA, 0xBB}
	script := &serverScript{
		reply: []frame{
			{data: textFrame("turn.start")},
			{binary: true, data: binaryAudioFrame("X-RequestId:test\r\nPath:audio\r\n\r\n", audio)},
		},
		closeAfterReply: true, // tear down before sending turn.end
	}
	srv := newTestServer(t, script)
	defer srv.Close()

	_, err := newClientFor(srv).Synthesize(context.Background(), "<speak/>")
	if err == nil {
		t.Fatal("Synthesize: expected error from abrupt close, got nil")
	}
	if !strings.Contains(err.Error(), "read frame") {
		t.Errorf("error = %q, want substring %q", err.Error(), "read frame")
	}
}
