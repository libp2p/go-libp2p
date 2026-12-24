package tcp_test

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/metrics"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	tls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"

	"github.com/stretchr/testify/require"
)

const (
	sinkProto = protocol.ID("/bench/sink")
	echoProto = protocol.ID("/bench/echo")
)

var securities = []struct {
	name string
	opt  libp2p.Option
}{
	{"noise", libp2p.Security(noise.ID, noise.New)},
	{"tls", libp2p.Security(tls.ID, tls.New)},
}

func newHost(b *testing.B, security libp2p.Option) host.Host {
	b.Helper()
	h, err := libp2p.New(
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.BandwidthReporter(metrics.NewBandwidthCounter()),
		libp2p.DisableRelay(),
		security,
	)
	require.NoError(b, err)
	b.Cleanup(func() { h.Close() })
	return h
}

func connectedHosts(b *testing.B, security libp2p.Option) (client, server host.Host) {
	b.Helper()
	client, server = newHost(b, security), newHost(b, security)
	require.NoError(b, client.Connect(context.Background(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}))
	return client, server
}

func forEachSecurity(b *testing.B, f func(*testing.B, libp2p.Option)) {
	for _, s := range securities {
		b.Run(s.name, func(b *testing.B) { f(b, s.opt) })
	}
}

func BenchmarkThroughput(b *testing.B) {
	forEachSecurity(b, func(b *testing.B, security libp2p.Option) {
		for _, size := range []int{128, 4 << 10, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("write=%d", size), func(b *testing.B) {
				client, server := connectedHosts(b, security)
				total := int64(size) * int64(b.N)
				done := make(chan error, 1)
				server.SetStreamHandler(sinkProto, func(s network.Stream) {
					defer s.Close()
					n, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, s, make([]byte, 64<<10))
					if err == nil && n != total {
						err = fmt.Errorf("received %d of %d bytes", n, total)
					}
					done <- err
				})
				s, err := client.NewStream(context.Background(), server.ID(), sinkProto)
				require.NoError(b, err)
				buf := make([]byte, size)

				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if _, err := s.Write(buf); err != nil {
						b.Fatal(err)
					}
				}
				require.NoError(b, s.CloseWrite())
				require.NoError(b, <-done)
			})
		}
	})
}

func BenchmarkRoundTrip(b *testing.B) {
	forEachSecurity(b, func(b *testing.B, security libp2p.Option) {
		client, server := connectedHosts(b, security)
		server.SetStreamHandler(echoProto, func(s network.Stream) {
			defer s.Close()
			buf := make([]byte, 128)
			for {
				if _, err := io.ReadFull(s, buf); err != nil {
					return
				}
				if _, err := s.Write(buf); err != nil {
					return
				}
			}
		})
		s, err := client.NewStream(context.Background(), server.ID(), echoProto)
		require.NoError(b, err)
		buf := make([]byte, 128)

		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := s.Write(buf); err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(s, buf); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkOpenStream(b *testing.B) {
	forEachSecurity(b, func(b *testing.B, security libp2p.Option) {
		client, server := connectedHosts(b, security)
		server.SetStreamHandler(echoProto, func(s network.Stream) {
			defer s.Close()
			// Not io.Copy: its 32kB buffer would dwarf the cost of the stream.
			buf := make([]byte, 1)
			if _, err := io.ReadFull(s, buf); err == nil {
				s.Write(buf)
			}
		})
		buf := make([]byte, 1)

		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			s, err := client.NewStream(context.Background(), server.ID(), echoProto)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := s.Write(buf); err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(s, buf); err != nil {
				b.Fatal(err)
			}
			s.Close()
		}
	})
}

// BenchmarkConnect includes the identify exchange: Connect waits for it.
func BenchmarkConnect(b *testing.B) {
	forEachSecurity(b, func(b *testing.B, security libp2p.Option) {
		client, server := newHost(b, security), newHost(b, security)
		info := peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}

		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := client.Connect(context.Background(), info); err != nil {
				b.Fatal(err)
			}
			if err := client.Network().ClosePeer(server.ID()); err != nil {
				b.Fatal(err)
			}
		}
	})
}
