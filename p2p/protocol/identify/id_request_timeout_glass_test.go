package identify

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	blhost "github.com/libp2p/go-libp2p/p2p/host/blank"
	swarmt "github.com/libp2p/go-libp2p/p2p/net/swarm/testing"

	"github.com/stretchr/testify/require"
)

// blockingWriteStream is a real stream whose Write blocks until a deadline is
// set, then fails when the deadline passes — the behaviour of a transport whose
// peer has stopped reading and whose send window is full. It is used to show
// that handleIdentifyRequest bounds the response write.
type blockingWriteStream struct {
	network.Stream
	deadline chan time.Time
}

func (s *blockingWriteStream) SetDeadline(t time.Time) error {
	select {
	case s.deadline <- t:
	default:
	}
	return nil
}

func (s *blockingWriteStream) Write(b []byte) (int, error) {
	select {
	case t := <-s.deadline:
		time.Sleep(time.Until(t))
		return 0, context.DeadlineExceeded
	case <-time.After(5 * time.Second):
		// No deadline was ever set: a well behaved handler must not reach here.
		return 0, context.DeadlineExceeded
	}
}

// Without a deadline on the request handler, a peer that never reads the
// response blocks the handler on the write forever. handleIdentifyRequest must
// set one, so the handler returns promptly.
func TestIdentifyRequestWriteTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	target := blhost.NewBlankHost(swarmt.GenSwarm(t))
	defer target.Close()
	ids, err := NewIDService(target, WithTimeout(200*time.Millisecond))
	require.NoError(t, err)
	defer ids.Close()
	ids.Start()

	returned := make(chan time.Duration, 1)
	target.SetStreamHandler(ID, func(s network.Stream) {
		start := time.Now()
		ids.handleIdentifyRequest(&blockingWriteStream{Stream: s, deadline: make(chan time.Time, 1)})
		returned <- time.Since(start)
	})

	source := blhost.NewBlankHost(swarmt.GenSwarm(t))
	defer source.Close()
	require.NoError(t, source.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: target.Addrs()}))
	s, err := source.NewStream(ctx, target.ID(), ID)
	require.NoError(t, err)
	defer s.Reset()

	select {
	case d := <-returned:
		require.Less(t, d, 3*time.Second, "handler took too long; the write was not bounded")
	case <-ctx.Done():
		t.Fatal("handleIdentifyRequest blocked on the response write: no deadline was set")
	}
}
