package rcmgr

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/x/rate"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

// openConns opens n connections in direction dir with addr as the remote
// address and returns how many were admitted. Each admitted connection is
// released at once, so only the rate limiter can reject them.
func openConns(rm network.ResourceManager, dir network.Direction, addr string, n int) int {
	endpoint := ma.StringCast(addr)
	admitted := 0
	for range n {
		s, err := rm.OpenConnection(dir, true, endpoint)
		if err != nil {
			continue
		}
		admitted++
		s.Done()
	}
	return admitted
}

// New connections are rate limited by default for every source address,
// localhost included. The bucket starts full and refills at RPS, so between
// Burst and Burst plus the refill during the loop are admitted.
func TestDefaultConnRateLimit(t *testing.T) {
	for _, tc := range []struct {
		addr  string
		limit rate.Limit
	}{
		{"/ip4/1.2.3.4/tcp/4001", defaultIPv4SubnetLimits[0].Limit},
		{"/ip6/2001:db8::1/tcp/4001", defaultIPv6SubnetLimits[0].Limit},
		{"/ip4/127.0.0.1/tcp/4001", defaultLoopbackLimit},
		{"/ip6/::1/tcp/4001", defaultLoopbackLimit},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			rm, err := NewResourceManager(NewFixedLimiter(DefaultLimits.AutoScale()))
			require.NoError(t, err)
			defer rm.Close()
			start := time.Now()
			admitted := openConns(rm, network.DirInbound, tc.addr, 20000)
			refill := int(tc.limit.RPS*time.Since(start).Seconds()) + 1
			require.Positive(t, admitted)
			require.GreaterOrEqual(t, admitted, tc.limit.Burst)
			require.LessOrEqual(t, admitted, tc.limit.Burst+refill)
		})
	}
}

// Outbound connections to localhost are dialed by this node itself and don't
// take tokens, so a flood of inbound localhost connections can't stop them.
// Outbound connections to other addresses are rate limited as before.
func TestConnRateLimitOutboundLoopback(t *testing.T) {
	rm, err := NewResourceManager(NewFixedLimiter(DefaultLimits.AutoScale()))
	require.NoError(t, err)
	defer rm.Close()
	for _, addr := range []string{"/ip4/127.0.0.1/tcp/4001", "/ip6/::1/tcp/4001"} {
		// Use up the localhost bucket with inbound connections.
		require.Less(t, openConns(rm, network.DirInbound, addr, 20000), 20000)
		require.Equal(t, 1000, openConns(rm, network.DirOutbound, addr, 1000))
	}
	require.LessOrEqual(t, openConns(rm, network.DirOutbound, "/ip4/1.2.3.4/tcp/4001", 1000), defaultIPv4SubnetLimits[0].Burst)
}

// A limiter set with WithConnRateLimiters applies to every connection except
// outbound connections to localhost, same as the default one.
func TestConnRateLimitCustomLimiterOutboundLoopback(t *testing.T) {
	limiter := &rate.Limiter{GlobalLimit: rate.Limit{RPS: 0.00001, Burst: 2}}
	rm, err := NewResourceManager(NewFixedLimiter(DefaultLimits.AutoScale()), WithConnRateLimiters(limiter))
	require.NoError(t, err)
	defer rm.Close()
	for _, addr := range []string{"/ip4/127.0.0.1/tcp/4001", "/ip6/::1/tcp/4001"} {
		require.Equal(t, 100, openConns(rm, network.DirOutbound, addr, 100))
	}
	require.Equal(t, 2, openConns(rm, network.DirInbound, "/ip4/127.0.0.1/tcp/4001", 100))
	require.Zero(t, openConns(rm, network.DirOutbound, "/ip4/1.2.3.4/tcp/4001", 100))
}
