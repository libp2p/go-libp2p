// Package nat implements NAT handling facilities
package nat

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net"
	"strings"
	"time"

	logging "github.com/libp2p/go-libp2p/gologshim"
	"github.com/libp2p/go-netroute"
)

var log = logging.Logger("internal/nat")

var ErrNoExternalAddress = errors.New("no external address")
var ErrNoInternalAddress = errors.New("no internal address")

type ErrNoNATFound struct {
	Errs []error
}

func (e ErrNoNATFound) Unwrap() []error {
	return e.Errs
}

func (e ErrNoNATFound) Error() string {
	errStrs := make([]string, 0, len(e.Errs))
	for _, err := range e.Errs {
		errStrs = append(errStrs, err.Error())
	}
	return fmt.Sprintf("no NAT found: [%s]", strings.Join(errStrs, "; "))
}

// protocol is either "udp" or "tcp"
type NAT interface {
	// Type returns the kind of NAT port mapping service that is used
	Type() string

	// GetDeviceAddress returns the internal address of the gateway device.
	GetDeviceAddress() (addr net.IP, err error)

	// GetExternalAddress returns the external address of the gateway device.
	GetExternalAddress() (addr net.IP, err error)

	// GetInternalAddress returns the address of the local host.
	GetInternalAddress() (addr net.IP, err error)

	// AddPortMapping maps a port on the local host to an external port.
	AddPortMapping(ctx context.Context, protocol string, internalPort int, description string, timeout time.Duration) (mappedExternalPort int, err error)

	// DeletePortMapping removes a port mapping.
	DeletePortMapping(ctx context.Context, protocol string, internalPort int) (err error)
}

// discoverNATs returns all NATs discovered in the network.
func discoverNATs(ctx context.Context) ([]NAT, []error) {
	type natsAndErrs struct {
		nats []NAT
		errs []error
	}
	upnpCh := make(chan natsAndErrs)
	pmpCh := make(chan natsAndErrs)

	go func() {
		defer close(upnpCh)

		// We do these UPNP queries sequentially because some routers will fail to handle parallel requests.
		nats, errs := discoverUPNP_IG1(ctx)

		// Do IG2 after IG1 so that its NAT devices will appear as "better" when we
		// find the best NAT to return below.
		n, e := discoverUPNP_IG2(ctx)
		nats = append(nats, n...)
		errs = append(errs, e...)

		if len(nats) == 0 {
			// We don't have a NAT. We should try querying all devices over
			// SSDP to find a InternetGatewayDevice. This shouldn't be necessary for
			// a well behaved router.
			n, e = discoverUPNP_GenIGDev(ctx)
			nats = append(nats, n...)
			errs = append(errs, e...)
		}

		select {
		case upnpCh <- natsAndErrs{nats, errs}:
		case <-ctx.Done():
		}
	}()

	go func() {
		defer close(pmpCh)
		nat, err := discoverNATPMP(ctx)
		var nats []NAT
		var errs []error
		if err != nil {
			errs = append(errs, err)
		} else {
			nats = append(nats, nat)
		}
		select {
		case pmpCh <- natsAndErrs{nats, errs}:
		case <-ctx.Done():
		}
	}()

	var nats []NAT
	var errs []error

	for upnpCh != nil || pmpCh != nil {
		select {
		case res := <-pmpCh:
			pmpCh = nil
			nats = append(nats, res.nats...)
			errs = append(errs, res.errs...)
		case res := <-upnpCh:
			upnpCh = nil
			nats = append(nats, res.nats...)
			errs = append(errs, res.errs...)
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
			return nats, errs
		}
	}
	return nats, errs
}

// DiscoverGateway attempts to find a gateway device.
func DiscoverGateway(ctx context.Context) (NAT, error) {
	nats, errs := discoverNATs(ctx)

	switch len(nats) {
	case 0:
		return nil, ErrNoNATFound{Errs: errs}
	case 1:
		if len(errs) > 0 {
			log.Debug("NAT found, but some potentially unrelated errors occurred", "errors", errs)
		}

		return nats[0], nil
	}
	gw, _ := getDefaultGateway()
	bestNAT := nats[0]
	natGw, _ := bestNAT.GetDeviceAddress()
	bestNATIsGw := gw != nil && natGw.Equal(gw)
	// 1. Prefer gateways discovered _last_. This is an OK heuristic for
	// discovering the most-upstream (furthest) NAT.
	// 2. Prefer gateways that actually match our known gateway address.
	// Some relays like to claim to be NATs even if they aren't.
	for _, nat := range nats[1:] {
		natGw, _ := nat.GetDeviceAddress()
		natIsGw := gw != nil && natGw.Equal(gw)

		if bestNATIsGw && !natIsGw {
			continue
		}

		bestNATIsGw = natIsGw
		bestNAT = nat
	}

	if len(errs) > 0 {
		log.Debug("NAT found, but some potentially unrelated errors occurred", "errors", errs)
	}
	return bestNAT, nil
}

var random = rand.New(rand.NewSource(time.Now().UnixNano()))

func randomPort() int {
	return random.Intn(math.MaxUint16-10000) + 10000
}

func getDefaultGateway() (net.IP, error) {
	router, err := netroute.New()
	if err != nil {
		return nil, err
	}

	_, ip, _, err := router.Route(net.IPv4zero)
	return ip, err
}

func getInternalAddress(deviceAddr net.IP) (net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	return findInternalAddress(deviceAddr, ifaces, (*net.Interface).Addrs)
}

func findInternalAddress(deviceAddr net.IP, ifaces []net.Interface, interfaceAddrs func(*net.Interface) ([]net.Addr, error)) (net.IP, error) {
	var firstErr error
	for i := range ifaces {
		addrs, err := interfaceAddrs(&ifaces[i])
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.Contains(deviceAddr) {
				return ipnet.IP, nil
			}
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, ErrNoInternalAddress
}
