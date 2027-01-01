package holepunch_test

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	"github.com/marcopolo/simnet"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	ma "github.com/multiformats/go-multiaddr"
)

// Closing the service ends an automatic attempt whose stream is stalled,
// instead of waiting for StreamTimeout.
func TestCloseDuringAutomaticAttempt(t *testing.T) {
	router := &simnet.SimpleFirewallRouter{}
	relay := MustNewHost(t,
		quicSimnet(true, router),
		libp2p.ListenAddrs(ma.StringCast("/ip4/1.2.0.1/udp/8000/quic-v1")),
		libp2p.DisableRelay(),
		libp2p.ResourceManager(&network.NullResourceManager{}),
		libp2p.WithFxOption(fx.Invoke(func(h host.Host) {
			_, err := relayv2.New(h)
			require.NoError(t, err)
		})),
	)
	h1 := MustNewHost(t,
		quicSimnet(false, router),
		libp2p.ListenAddrs(ma.StringCast("/ip4/2.2.0.1/udp/8000/quic-v1")),
		libp2p.ResourceManager(&network.NullResourceManager{}),
		connectToRelay(&relay),
	)
	h2 := MustNewHost(t,
		quicSimnet(false, router),
		libp2p.ForceReachabilityPrivate(),
		libp2p.ListenAddrs(ma.StringCast("/ip4/2.2.0.2/udp/8001/quic-v1")),
		libp2p.ResourceManager(&network.NullResourceManager{}),
		connectToRelay(&relay),
	)
	defer h1.Close()
	defer h2.Close()
	defer relay.Close()

	hps := addHolePunchService(t, h2, []ma.Multiaddr{ma.StringCast("/ip4/2.2.0.2/udp/8001/quic-v1")})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	h1.SetStreamHandler(holepunch.Protocol, func(s network.Stream) {
		defer s.Reset()
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})

	var circuit ma.Multiaddr
	require.Eventually(t, func() bool {
		for _, a := range h2.Addrs() {
			if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil {
				circuit = a
				return true
			}
		}
		return false
	}, 10*time.Second, 100*time.Millisecond)
	// The inbound relayed connection is what starts h2's automatic attempt.
	require.NoError(t, h1.Connect(context.Background(), peer.AddrInfo{ID: h2.ID(), Addrs: []ma.Multiaddr{circuit}}))
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the automatic attempt never opened its stream")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		hps.Close()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close still blocked after 10s")
	}
}
