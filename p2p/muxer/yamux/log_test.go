package yamux

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// A peer that doesn't speak yamux makes the session fail. What go-yamux logs
// about it is the only thing that says why, so it has to reach our logger.
func TestSessionErrorIsLogged(t *testing.T) {
	var out syncBuffer
	old := log
	log = slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	defer func() { log = old }()

	require.IsType(t, logWriter{}, DefaultTransport.LogOutput, "go-yamux's log output isn't passed on")

	local, remote := net.Pipe()
	defer remote.Close()
	conn, err := DefaultTransport.NewConn(local, true, nil)
	require.NoError(t, err)
	defer conn.Close()

	// The start of a multistream-select handshake, where a yamux header is expected.
	go remote.Write([]byte("\x13/multistream/1.0.0\n"))

	require.Eventually(t, func() bool {
		return strings.Contains(out.String(), "Invalid protocol version")
	}, 5*time.Second, 10*time.Millisecond)
	logged := out.String()
	require.Contains(t, logged, `msg="[ERR] yamux: Invalid protocol version: 19"`, "message or go-yamux's timestamp")
	require.Contains(t, logged, "level=DEBUG")
	require.Contains(t, logged, "remote_addr=pipe")
}

// Without debug logging go-yamux's messages are discarded, as they cost
// something to format and a peer can cause some of them.
func TestLogOutputDiscardsWithoutDebug(t *testing.T) {
	old := log
	defer func() { log = old }()

	log = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo}))
	require.Equal(t, io.Discard, logOutput(nil))

	log = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	require.IsType(t, logWriter{}, logOutput(nil))
}

func TestLogWriterKeepsMessageWithoutTimestamp(t *testing.T) {
	var out syncBuffer
	old := log
	log = slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	defer func() { log = old }()

	_, err := logWriter{}.Write([]byte("yamux: read tcp [::1]:4001: i/o timeout\n"))
	require.NoError(t, err)
	require.Contains(t, out.String(), `msg="yamux: read tcp [::1]:4001: i/o timeout"`)
}
