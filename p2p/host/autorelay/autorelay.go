package autorelay

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/host/eventbus"

	logging "github.com/libp2p/go-libp2p/gologshim"

	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

var log = logging.Logger("autorelay")

type AutoRelay struct {
	refCount  sync.WaitGroup
	ctx       context.Context
	ctxCancel context.CancelFunc

	mx     sync.Mutex
	status network.Reachability

	relayFinder *relayFinder

	host host.Host

	metricsTracer MetricsTracer
}

func NewAutoRelay(host host.Host, opts ...Option) (*AutoRelay, error) {
	r := &AutoRelay{
		host:   host,
		status: network.ReachabilityUnknown,
	}
	conf := defaultConfig
	for _, opt := range opts {
		if err := opt(&conf); err != nil {
			return nil, err
		}
	}
	r.ctx, r.ctxCancel = context.WithCancel(context.Background())
	rf, err := newRelayFinder(host, &conf)
	if err != nil {
		return nil, fmt.Errorf("failed to create autorelay: %w", err)
	}
	r.relayFinder = rf
	r.metricsTracer = &wrappedMetricsTracer{conf.metricsTracer}

	return r, nil
}

// IsPeerInBackoff return true if the peer in backoff list currently
func (r *AutoRelay) IsPeerInBackoff(peerID peer.ID) bool {
	r.relayFinder.candidateMx.Lock()
	defer r.relayFinder.candidateMx.Unlock()

	_, ok := r.relayFinder.backoff[peerID]
	return ok
}

func (r *AutoRelay) Start() {
	r.refCount.Go(func() {
		r.background()
	})
}

func (r *AutoRelay) background() {
	sub, err := r.host.EventBus().Subscribe(
		[]any{new(event.EvtLocalReachabilityChanged), new(event.EvtLocalAddressesUpdated)},
		eventbus.Name("autorelay (background)"),
	)
	if err != nil {
		log.Debug("failed to subscribe to reachability and address events", "err", err)
		return
	}
	defer sub.Close()

	// Don't do anything before the first reachability event.
	hasReachability := false
	for {
		select {
		case <-r.ctx.Done():
			return
		case ev, ok := <-sub.Out():
			if !ok {
				return
			}
			if evt, ok := ev.(event.EvtLocalReachabilityChanged); ok {
				hasReachability = true
				r.mx.Lock()
				r.status = evt.Reachability
				r.mx.Unlock()
			}
			if !hasReachability {
				continue
			}
			r.updateRelayFinder()
		}
	}
}

// updateRelayFinder starts or stops the relay finder depending on our
// reachability and the addresses that we advertise.
func (r *AutoRelay) updateRelayFinder() {
	r.mx.Lock()
	status := r.status
	r.mx.Unlock()

	// Being publicly reachable is of no use to others if we don't advertise a
	// public address, e.g. because too few peers have observed it yet. Keep
	// using relays until we do.
	if status == network.ReachabilityPublic && slices.ContainsFunc(r.host.Addrs(), isDirectPublicAddr) {
		r.relayFinder.Stop()
		r.relayFinder.clearAddrs()
		r.metricsTracer.RelayFinderStatus(false)
		return
	}

	err := r.relayFinder.Start()
	if errors.Is(err, errAlreadyRunning) {
		log.Debug("tried to start already running relay finder")
	} else if err != nil {
		log.Error("failed to start relay finder", "err", err)
	} else {
		r.metricsTracer.RelayFinderStatus(true)
	}
}

func isDirectPublicAddr(a ma.Multiaddr) bool {
	return !isRelayAddr(a) && manet.IsPublicAddr(a)
}

func (r *AutoRelay) Close() error {
	r.ctxCancel()
	err := r.relayFinder.Stop()
	r.refCount.Wait()
	return err
}
