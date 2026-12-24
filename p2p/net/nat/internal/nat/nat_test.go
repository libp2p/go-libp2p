package nat

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFindInternalAddress(t *testing.T) {
	gateway := net.IPv4(192, 0, 2, 1)
	unavailable := net.Interface{Index: 1}
	unrelated := net.Interface{Index: 2}
	matching := net.Interface{Index: 3}
	lookupErr := errors.New("interface disappeared")
	matchingIP := net.IPv4(192, 0, 2, 10)
	mask := net.CIDRMask(24, 32)
	interfaceAddrs := func(iface *net.Interface) ([]net.Addr, error) {
		switch iface.Index {
		case unavailable.Index:
			return nil, lookupErr
		case unrelated.Index:
			return []net.Addr{&net.IPNet{IP: net.IPv4(198, 51, 100, 10), Mask: mask}}, nil
		default:
			return []net.Addr{&net.IPNet{IP: matchingIP, Mask: mask}}, nil
		}
	}

	t.Run("matches after interface error", func(t *testing.T) {
		ip, err := findInternalAddress(gateway, []net.Interface{unavailable, unrelated, matching}, interfaceAddrs)
		require.NoError(t, err)
		require.True(t, matchingIP.Equal(ip))
	})

	t.Run("reports interface error if nothing matches", func(t *testing.T) {
		ip, err := findInternalAddress(gateway, []net.Interface{unavailable, unrelated}, interfaceAddrs)
		require.ErrorIs(t, err, lookupErr)
		require.Nil(t, ip)
	})

	t.Run("reports no internal address if all interfaces were readable", func(t *testing.T) {
		ip, err := findInternalAddress(gateway, []net.Interface{unrelated}, interfaceAddrs)
		require.ErrorIs(t, err, ErrNoInternalAddress)
		require.Nil(t, ip)
	})
}
