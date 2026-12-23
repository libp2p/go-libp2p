//go:build nocover

package swarm

import (
	"fmt"
	"testing"

	ma "github.com/multiformats/go-multiaddr"
)

// scoreAddrs returns addresses of every shape score handles.
func scoreAddrs() []ma.Multiaddr {
	hosts := []string{"/ip4/1.2.3.4", "/ip6/2001:db8::1", "/ip4/192.168.0.1", "/dns4/example.com"}
	ports := []int{1, 443, 4001, 65535}
	const shapesPerHostPort = 7
	const extras = 3
	addrs := make([]ma.Multiaddr, 0, len(hosts)*len(ports)*shapesPerHostPort+extras)
	for _, h := range hosts {
		for _, p := range ports {
			addrs = append(addrs,
				ma.StringCast(fmt.Sprintf("%s/udp/%d/quic-v1", h, p)),
				ma.StringCast(fmt.Sprintf("%s/udp/%d/quic-v1/webtransport", h, p)),
				ma.StringCast(fmt.Sprintf("%s/udp/%d/webrtc-direct", h, p)),
				ma.StringCast(fmt.Sprintf("%s/tcp/%d", h, p)),
				ma.StringCast(fmt.Sprintf("%s/tcp/%d/ws", h, p)),
				ma.StringCast(fmt.Sprintf("%s/tcp/%d/tls/ws", h, p)),
				ma.StringCast(fmt.Sprintf("%s/tcp/%d/p2p/12D3KooWGQmdpzHXCqLno4mMxWXKNFQHASBeF99gTm2JR8Vu5Bdc/p2p-circuit", h, p)),
			)
		}
	}
	return append(addrs,
		ma.StringCast("/ip4/1.2.3.4"),
		ma.StringCast("/ip6/2001:db8::1"),
		ma.StringCast("/unix/tmp/sock"),
	)
}

func TestScoreNoAllocNoCover(t *testing.T) {
	addrs := scoreAddrs()
	if n := testing.AllocsPerRun(100, func() {
		for _, a := range addrs {
			_ = score(a)
		}
	}); n != 0 {
		t.Errorf("score allocates %v times per run, want 0", n)
	}
}
