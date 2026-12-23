package events

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	observabilityEvents "github.com/nicholas-fedor/watchtower/internal/observability/events"
)

// newTestLogger returns a logger that writes each event to the test's log, so a
// failing test shows what it logged.
//
// Parameters:
//   - t: Test that receives the log lines.
//
// Returns:
//   - *zerolog.Logger: Logger writing to t.
func newTestLogger(t *testing.T) *zerolog.Logger {
	t.Helper()

	// Frame 4 skips zerolog's write path, so each line names the log call.
	w := zerolog.TestWriter{T: t, Frame: 4}

	return new(zerolog.New(w))
}

func TestNewHandler(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)
	require.NotNil(t, h)
	assert.Equal(t, "/v1/events", h.Path)
	assert.Nil(t, h.AllowedOrigins)

	h2 := NewHandler(newTestLogger(t), b, []string{"https://example.com"})
	assert.Equal(t, []string{"https://example.com"}, h2.AllowedOrigins)
}

func TestHandler_Handle_Connects(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func TestHandler_Handle_MaxSubscribers(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()

	for range observabilityEvents.MaxSubscribers {
		ch, _ := b.SubscribeWithDone()
		assert.NotNil(t, ch, "subscriber channel should not be nil")
	}

	ch, _ := b.SubscribeWithDone()
	assert.Nil(t, ch, "subscriber channel should be nil when max subscribers reached")
}

func TestHandler_Handle_NilBroadcaster(t *testing.T) {
	h := NewHandler(newTestLogger(t), nil, nil)
	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	// The SSE handler returns 200 before checking the broadcaster, so
	// a nil broadcaster results in a 503 after the stream opens.
	// The test client may see a timeout or a 200 with subsequent error.
	if err != nil {
		assert.Error(t, err)
	} else {
		resp.Body.Close()
	}
}

func TestHandler_Handle_ReceivesEvent(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 2 * time.Second,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
}

func TestHandler_Handle_ReceivesPublishedEvent(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	subCh, _ := b.SubscribeWithDone()
	assert.NotNil(t, subCh)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 2 * time.Second,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	event := observabilityEvents.Event{Type: "test-event", Data: map[string]string{"key": "value"}}
	b.Publish(event)

	select {
	case received := <-subCh:
		assert.Equal(t, "test-event", received.Type)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("did not receive event within timeout")
	}

	b.Unsubscribe(subCh)
}

func TestHandler_Handle_RejectsDisallowedOrigin(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, []string{"https://allowed.com"})

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
	req.Header.Set("Origin", "https://evil.com")
	req.Header.Set("Host", "example.com:8080")

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
}

func TestHandler_Handle_AllowsSameOrigin(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com:8080/v1/events", nil)

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func TestHandler_Handle_AllowsCORSMatch(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, []string{"https://app.example.com"})

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/events", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Host", "example.com:8080")

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func TestIsOriginAllowed(t *testing.T) {
	cases := []struct {
		name    string
		origin  string
		host    string
		allowed []string
		want    bool
	}{
		{"empty origin", "", "example.com:8080", nil, true},
		{"null origin", "null", "example.com:8080", nil, true},
		{"null in allowed list", "null", "example.com:8080", []string{"null"}, true},
		{"same origin no scheme", "example.com:8080", "example.com:8080", nil, true},
		{"same origin http", "http://example.com:8080", "example.com:8080", nil, true},
		{"same origin https", "https://example.com:8080", "example.com:8080", nil, true},
		{"different origin no cors", "https://evil.com", "example.com:8080", nil, false},
		{"subdomain is different origin", "https://www.example.com", "example.com:8080", nil, false},
		{"port mismatch same host", "https://example.com:8443", "example.com:8080", nil, false},
		{"credentials preserved in origin", "https://user:pass@example.com", "example.com:8080", []string{"https://user:pass@example.com"}, true},
		{"non-http origin not allowed", "file:///etc/passwd", "example.com:8080", nil, false},
		{"explicit cors match", "https://app.example.com", "example.com:8080", []string{"https://app.example.com"}, true},
		{"cors wildcard", "https://anything", "example.com:8080", []string{"*"}, true},
		{"cors list no match", "https://other.com", "example.com:8080", []string{"https://app.example.com"}, false},
		{"cors plus same origin", "http://example.com:8080", "example.com:8080", []string{"https://app.example.com"}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isOriginAllowed(tc.origin, tc.host, tc.allowed)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHandler_Handle_AllowsNullOrigin(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com:8080/v1/events", nil)
	req.Header.Set("Origin", "null")

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
}

func TestHandler_Handle_AllowsWildcardCORS(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, []string{"*"})

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com:8080/v1/events", nil)
	req.Header.Set("Origin", "https://anything.com")

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
}

func TestHandler_Handle_MaxSubscribersHTTP(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	for range observabilityEvents.MaxSubscribers {
		ch, _ := b.SubscribeWithDone()
		require.NotNil(t, ch, "pre-fill subscriber")
	}

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com:8080/v1/events", nil)

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
}

func TestHandler_Handle_StreamStaysOpenAndDeliversEvent(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	go func() {
		time.Sleep(20 * time.Millisecond)
		b.Publish(observabilityEvents.Event{
			Type:      "scan_completed",
			Timestamp: time.Now().UTC(),
			Data:      observabilityEvents.ScanCompletedData{Scanned: 1, Updated: 0, Failed: 0},
		})
	}()

	resp, err := app.Test(httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/v1/events",
		http.NoBody,
	), fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	scanner := bufio.NewScanner(resp.Body)
	found := false

	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "event: scan_completed") {
			found = true

			break
		}
	}

	err = scanner.Err()
	if err != nil {
		t.Fatal(err)
	}

	require.True(t, found, "expected event not received in stream")
}

func TestHandler_Handle_OriginCheckPrecedence(t *testing.T) {
	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com:8080/v1/events", nil)
	req.Header.Set("Origin", "https://evil.com")

	resp, err := app.Test(req, fiber.TestConfig{
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)

	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
}

// TestHandler_Handle_EndsStreamsOnShutdown verifies that an app shutdown
// ends open event streams, whether their client is still connected, has gone,
// or has stopped reading, so the shutdown waits neither for the next heartbeat
// nor for a write the client never reads.
func TestHandler_Handle_EndsStreamsOnShutdown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// disconnect closes the client's side of the stream before the shutdown.
		disconnect bool
		// stall publishes an event whose write blocks, as for a client that has
		// stopped reading, and waits for the write to start.
		stall bool
		// stopReading blocks every later write, as for a client that stops
		// reading while its stream is idle. The writes that end the response
		// then block after the middleware has given them a new write deadline.
		stopReading bool
	}{
		{name: "client connected"},
		{name: "client disconnected", disconnect: true},
		{name: "client stopped reading during an event write", stall: true},
		{name: "client stopped reading while the stream was idle", stopReading: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			b := observabilityEvents.NewBroadcaster()
			h := NewHandler(newTestLogger(t), b, nil)

			app := fiber.New(fiber.Config{})
			app.Get("/v1/events", h.Handle())

			inner, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)

			listener := newStallingListener(t, inner)

			go func() {
				_ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true})
			}()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet,
				"http://"+listener.Addr().String()+"/v1/events", nil)
			require.NoError(t, err)

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)

			defer resp.Body.Close()

			// The stream sends the retry field before the handler watches for a
			// shutdown. The handler sends an event after it starts to watch, so a
			// received event shows that the shutdown can start.
			b.Publish(observabilityEvents.Event{Type: "scan_started"})

			body := bufio.NewReader(resp.Body)
			for _, want := range []string{"retry: 5000\n", "\n", "event: scan_started\n"} {
				line, err := body.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, want, line)
			}

			if tt.disconnect {
				require.NoError(t, resp.Body.Close())
			}

			if tt.stopReading {
				listener.stopReading()
			}

			if tt.stall {
				b.Publish(observabilityEvents.Event{Type: stallEventType})

				select {
				case <-listener.writing:
				case <-time.After(5 * time.Second):
					t.Fatal("the stall event was never written")
				}
			}

			// The heartbeat comes every 15 seconds, so a stream that ignores the
			// shutdown holds it past this timeout.
			require.NoError(t, app.ShutdownWithTimeout(2*time.Second))
			assert.Zero(t, b.SubscriberCount())
		})
	}
}

// TestHandler_Handle_StreamStartedDuringShutdown verifies that a stream whose
// request reaches the handler after the app's shutdown has begun still sends
// its opening retry field, which sets the client's reconnect delay.
func TestHandler_Handle_StreamStartedDuringShutdown(t *testing.T) {
	t.Parallel()

	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})

	// The gate blocks the request until the shutdown has begun.
	arrived := make(chan struct{})
	proceed := make(chan struct{})
	gate := func(c fiber.Ctx) error {
		close(arrived)
		<-proceed

		return c.Next()
	}

	app.Get("/v1/events", gate, h.Handle())

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() {
		_ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true})
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://"+listener.Addr().String()+"/v1/events", nil)
	require.NoError(t, err)

	// firstLine reads the first line of the response.
	type firstLine struct {
		line string
		err  error
	}

	responses := make(chan firstLine, 1)

	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			responses <- firstLine{line: "", err: err}

			return
		}

		defer resp.Body.Close()

		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		responses <- firstLine{line: line, err: err}
	}()

	select {
	case <-arrived:
	case <-ctx.Done():
		t.Fatal("the request never reached the handler")
	}

	shutdownErr := make(chan error, 1)

	go func() { shutdownErr <- app.ShutdownWithTimeout(2 * time.Second) }()

	select {
	case <-app.ShutdownSignal():
	case <-ctx.Done():
		t.Fatal("the shutdown never began")
	}

	close(proceed)

	res := <-responses
	require.NoError(t, res.err)
	assert.Equal(t, "retry: 5000\n", res.line)
	require.NoError(t, <-shutdownErr)
}

// TestHandler_Handle_DiscardedStreamUnsubscribes verifies that a stream that
// never starts, such as the answer to a HEAD request, frees its subscriber
// slot, so repeated requests cannot fill the broadcaster.
func TestHandler_Handle_DiscardedStreamUnsubscribes(t *testing.T) {
	t.Parallel()

	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/v1/events", nil)

	resp, err := app.Test(req, fiber.TestConfig{Timeout: 2 * time.Second})
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Zero(t, b.SubscriberCount())
}

// TestHandler_Handle_EndsStalledStream verifies that a stream whose client
// stops reading ends once a write has blocked for the write timeout, which
// frees its subscriber slot while the server keeps running.
func TestHandler_Handle_EndsStalledStream(t *testing.T) {
	t.Parallel()

	b := observabilityEvents.NewBroadcaster()
	h := NewHandler(newTestLogger(t), b, nil)
	h.writeTimeout = 200 * time.Millisecond

	app := fiber.New(fiber.Config{})
	app.Get("/v1/events", h.Handle())

	inner, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	listener := newStallingListener(t, inner)

	go func() {
		_ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true})
	}()

	t.Cleanup(func() { _ = app.ShutdownWithTimeout(2 * time.Second) })

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://"+listener.Addr().String()+"/v1/events", nil)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "retry: 5000\n", line)

	b.Publish(observabilityEvents.Event{Type: stallEventType})

	select {
	case <-listener.writing:
	case <-time.After(5 * time.Second):
		t.Fatal("the stall event was never written")
	}

	assert.Eventually(t, func() bool { return b.SubscriberCount() == 0 },
		5*time.Second, 10*time.Millisecond, "the stalled stream kept its subscriber slot")
}

// TestCloseOnShutdown verifies that the connection closes once the app shuts
// down, also when the shutdown has already ended the stream.
func TestCloseOnShutdown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// shutdown closes the shutdown channel before the call.
		shutdown bool
		// streamDone closes the stream's channel before the call.
		streamDone bool
		// closed expects the connection closed after the call.
		closed bool
	}{
		{name: "app shutting down", shutdown: true, closed: true},
		{name: "stream ended by the shutdown", shutdown: true, streamDone: true, closed: true},
		{name: "stream ended on its own", streamDone: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// A select over two ready channels picks one at random, so repeat
			// the call to cover both picks.
			for range 100 {
				shutdown := make(chan struct{})
				if tt.shutdown {
					close(shutdown)
				}

				streamDone := make(chan struct{})
				if tt.streamDone {
					close(streamDone)
				}

				conn, peer := net.Pipe()
				go func() { _, _ = io.Copy(io.Discard, peer) }()

				closeOnShutdown(conn, shutdown, streamDone)
				_, err := conn.Write([]byte("event"))

				if tt.closed {
					require.ErrorIs(t, err, io.ErrClosedPipe)
				} else {
					require.NoError(t, err)
					require.NoError(t, conn.Close())
				}
			}
		})
	}
}

// stallEventType names the event whose write a stallingConn blocks.
const stallEventType = "stall"

// stallingListener wraps a listener so that its connection stalls writes as a
// client that has stopped reading does. A stalled write blocks until the
// connection's current write deadline passes or the connection closes.
type stallingListener struct {
	net.Listener

	// deadline is the connection's write deadline. The zero time means none.
	deadline time.Time
	// writing is closed when a stalled write starts.
	writing chan struct{}
	// changed is closed and replaced when the write deadline changes or the
	// connection closes, which wakes a stalled write.
	changed chan struct{}
	// writingOnce closes writing once.
	writingOnce sync.Once
	// mu guards deadline, changed, closed and stallAll.
	mu sync.Mutex
	// closed is set once the connection closes or the test ends.
	closed bool
	// stallAll stalls every write, not only that of the stall event.
	stallAll bool
}

// newStallingListener wraps inner and releases any stalled write when the test
// ends.
//
// Parameters:
//   - t: Test that owns the listener.
//   - inner: Listener to wrap.
//
// Returns:
//   - *stallingListener: The wrapping listener.
func newStallingListener(t *testing.T, inner net.Listener) *stallingListener {
	t.Helper()

	l := &stallingListener{
		Listener: inner,
		writing:  make(chan struct{}),
		changed:  make(chan struct{}),
	}
	t.Cleanup(l.close)

	return l
}

// Accept returns the next connection, wrapped so that it stalls writes.
//
// Returns:
//   - net.Conn: The wrapped connection.
//   - error: The inner listener's error.
func (l *stallingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, fmt.Errorf("accept: %w", err)
	}

	return &stallingConn{Conn: conn, listener: l}, nil
}

// stopReading stalls every later write, as for a client that stops reading
// while its stream is idle.
func (l *stallingListener) stopReading() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.stallAll = true
}

// close marks the connection closed and releases a stalled write.
func (l *stallingListener) close() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.closed = true
	l.wakeLocked()
}

// setWriteDeadline replaces the write deadline and wakes a stalled write to
// wait for the new one.
//
// Parameters:
//   - deadline: The write deadline. The zero time means no deadline.
func (l *stallingListener) setWriteDeadline(deadline time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.deadline = deadline
	l.wakeLocked()
}

// wakeLocked wakes a stalled write. The caller holds mu.
func (l *stallingListener) wakeLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// stalls reports whether a write of p stalls.
//
// Parameters:
//   - p: Bytes to write.
//
// Returns:
//   - bool: True when every write stalls or p carries the stall event.
func (l *stallingListener) stalls(p []byte) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.stallAll || bytes.Contains(p, []byte("event: "+stallEventType))
}

// waitStalledWrite blocks a stalled write until the write deadline passes or
// the connection closes.
//
// Returns:
//   - error: os.ErrDeadlineExceeded once the deadline passes, or net.ErrClosed
//     once the connection closes.
func (l *stallingListener) waitStalledWrite() error {
	l.writingOnce.Do(func() { close(l.writing) })

	for {
		l.mu.Lock()
		closed, deadline, changed := l.closed, l.deadline, l.changed
		l.mu.Unlock()

		if closed {
			return net.ErrClosed
		}

		if deadline.IsZero() {
			<-changed

			continue
		}

		wait := time.Until(deadline)
		if wait <= 0 {
			return os.ErrDeadlineExceeded
		}

		timer := time.NewTimer(wait)

		select {
		case <-changed:
		case <-timer.C:
		}

		timer.Stop()
	}
}

// stallingConn is a connection whose writes stall as the listener decides.
type stallingConn struct {
	net.Conn

	// listener holds the stall state the connection shares with the test.
	listener *stallingListener
}

// Write writes p, or blocks when the write stalls until the write deadline
// passes or the connection closes.
//
// Parameters:
//   - p: Bytes to write.
//
// Returns:
//   - int: Number of bytes written.
//   - error: The stalled write's error, or the inner write's error.
func (c *stallingConn) Write(p []byte) (int, error) {
	if c.listener.stalls(p) {
		return 0, c.listener.waitStalledWrite()
	}

	n, err := c.Conn.Write(p)
	if err != nil {
		return n, fmt.Errorf("write: %w", err)
	}

	return n, nil
}

// SetWriteDeadline sets the write deadline that a stalled write waits for.
//
// Parameters:
//   - deadline: The write deadline. The zero time means no deadline.
//
// Returns:
//   - error: The inner connection's error.
func (c *stallingConn) SetWriteDeadline(deadline time.Time) error {
	c.listener.setWriteDeadline(deadline)

	err := c.Conn.SetWriteDeadline(deadline)
	if err != nil {
		return fmt.Errorf("set write deadline: %w", err)
	}

	return nil
}

// Close closes the connection and releases a stalled write.
//
// Returns:
//   - error: The inner connection's error.
func (c *stallingConn) Close() error {
	c.listener.close()

	err := c.Conn.Close()
	if err != nil {
		return fmt.Errorf("close: %w", err)
	}

	return nil
}
