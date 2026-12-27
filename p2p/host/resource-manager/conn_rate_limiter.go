package rcmgr

import (
	"net/netip"
	"time"

	"github.com/libp2p/go-libp2p/x/rate"
)

var defaultIPv4SubnetLimits = []rate.SubnetLimit{
	{
		PrefixLength: 32,
		Limit:        rate.Limit{RPS: 0.2, Burst: 2 * defaultMaxConcurrentConns},
	},
}

var defaultIPv6SubnetLimits = []rate.SubnetLimit{
	{
		PrefixLength: 56,
		Limit:        rate.Limit{RPS: 0.2, Burst: 2 * defaultMaxConcurrentConns},
	},
	{
		PrefixLength: 48,
		Limit:        rate.Limit{RPS: 0.5, Burst: 10 * defaultMaxConcurrentConns},
	},
}

// defaultLoopbackLimit is the rate limit for new inbound connections from
// localhost. 127.0.0.0/8 and ::1 each get their own bucket with this limit.
// It's far above the per subnet limits, as local tooling and nodes behind a
// local proxy open many connections from one address. It still has to be
// finite: every new connection costs a handshake, so without a limit a local
// client can keep the node's CPUs busy with handshakes alone.
var defaultLoopbackLimit = rate.Limit{RPS: 100, Burst: 1000}

// defaultNetworkPrefixLimits exempt localhost from the per subnet limits and
// apply defaultLoopbackLimit to it instead.
var defaultNetworkPrefixLimits = []rate.PrefixLimit{
	{
		Prefix: netip.MustParsePrefix("127.0.0.0/8"),
		Limit:  defaultLoopbackLimit,
	},
	{
		Prefix: netip.MustParsePrefix("::1/128"),
		Limit:  defaultLoopbackLimit,
	},
}

// WithConnRateLimiters sets a custom rate limiter for new connections.
// connRateLimiter is used for OpenConnection calls, except outbound
// connections to localhost.
func WithConnRateLimiters(connRateLimiter *rate.Limiter) Option {
	return func(rm *resourceManager) error {
		rm.connRateLimiter = connRateLimiter
		return nil
	}
}

func newConnRateLimiter() *rate.Limiter {
	return &rate.Limiter{
		NetworkPrefixLimits: defaultNetworkPrefixLimits,
		GlobalLimit:         rate.Limit{},
		SubnetRateLimiter: rate.SubnetLimiter{
			IPv4SubnetLimits: defaultIPv4SubnetLimits,
			IPv6SubnetLimits: defaultIPv6SubnetLimits,
			GracePeriod:      1 * time.Minute,
		},
	}
}
