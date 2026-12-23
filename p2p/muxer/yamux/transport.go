package yamux

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"net"

	"github.com/libp2p/go-libp2p/core/network"
	logging "github.com/libp2p/go-libp2p/gologshim"

	"github.com/libp2p/go-yamux/v5"
)

var log = logging.Logger("yamux")

var DefaultTransport *Transport

// logWriter writes what go-yamux logs to our logger, at debug level.
type logWriter struct {
	remote net.Addr // of the connection the session runs on, if known
}

// logOutput returns where go-yamux logs for a connection to remote.
//
// Formatting a message costs go-yamux something even if we then drop it, and
// a peer can cause some of them. So they are only taken when they will be
// logged. This is decided once per connection.
func logOutput(remote net.Addr) io.Writer {
	if log.Enabled(context.Background(), slog.LevelDebug) {
		return logWriter{remote: remote}
	}
	return io.Discard
}

// go-yamux puts this in front of every message.
const logTimestampLen = len("2006/01/02 15:04:05 ")

func (w logWriter) Write(p []byte) (int, error) {
	msg := p
	if len(msg) > logTimestampLen && msg[4] == '/' && msg[logTimestampLen-1] == ' ' {
		msg = msg[logTimestampLen:]
	}
	log.Debug(string(bytes.TrimSpace(msg)), "remote_addr", w.remote)
	return len(p), nil
}

const ID = "/yamux/1.0.0"

func init() {
	config := yamux.DefaultConfig()
	// We've bumped this to 16MiB as this critically limits throughput.
	//
	// 1MiB means a best case of 10MiB/s (83.89Mbps) on a connection with
	// 100ms latency. The default gave us 2.4MiB *best case* which was
	// totally unacceptable.
	config.MaxStreamWindowSize = uint32(16 * 1024 * 1024)
	// go-yamux logs why a session failed, e.g. that the peer doesn't speak
	// yamux. NewConn passes that on to our logger when debug logging is on.
	config.LogOutput = logWriter{}
	// We always run over a security transport that buffers internally
	// (i.e., uses a block cipher).
	config.ReadBufSize = 0
	// Leave room for the encryption overhead of a full frame, so that it fits in
	// a 64kB buffer: 4 TLS records at 22 bytes each, or one Noise message.
	config.MaxMessageSize = 64<<10 - 4*22
	// Effectively disable the incoming streams limit.
	// This is now dynamically limited by the resource manager.
	config.MaxIncomingStreams = math.MaxUint32
	DefaultTransport = (*Transport)(config)
}

// Transport implements mux.Multiplexer that constructs
// yamux-backed muxed connections.
type Transport yamux.Config

var _ network.Multiplexer = &Transport{}

func (t *Transport) NewConn(nc net.Conn, isServer bool, scope network.PeerScope) (network.MuxedConn, error) {
	var newSpan func() (yamux.MemoryManager, error)
	if scope != nil {
		newSpan = func() (yamux.MemoryManager, error) { return scope.BeginSpan() }
	}

	config := *t.Config()
	if _, ok := config.LogOutput.(logWriter); ok {
		config.LogOutput = logOutput(nc.RemoteAddr())
	}

	var s *yamux.Session
	var err error
	if isServer {
		s, err = yamux.Server(nc, &config, newSpan)
	} else {
		s, err = yamux.Client(nc, &config, newSpan)
	}
	if err != nil {
		return nil, err
	}
	return NewMuxedConn(s), nil
}

func (t *Transport) Config() *yamux.Config {
	return (*yamux.Config)(t)
}
