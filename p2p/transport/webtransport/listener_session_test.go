package libp2pwebtransport

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	tpt "github.com/libp2p/go-libp2p/core/transport"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/quicreuse"

	ma "github.com/multiformats/go-multiaddr"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
	"github.com/stretchr/testify/require"
)

type countingRcmgr struct {
	network.NullResourceManager
	opened, done atomic.Int32
}

func (m *countingRcmgr) OpenConnection(network.Direction, bool, ma.Multiaddr) (network.ConnManagementScope, error) {
	m.opened.Add(1)
	return &countingScope{m: m}, nil
}

type countingScope struct {
	network.NullScope
	m *countingRcmgr
}

func (s *countingScope) Done() { s.m.done.Add(1) }

// sessionTestSetup starts a listener and returns a raw WebTransport client
// connection to it, so a test can open several sessions on one QUIC connection.
func sessionTestSetup(t *testing.T) (tpt.Listener, peer.ID, *countingRcmgr, *quic.Conn, *webtransport.ClientConn) {
	t.Helper()
	key, _, err := ic.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(key)
	require.NoError(t, err)
	cm, err := quicreuse.NewConnManager(quic.StatelessResetKey{}, quic.TokenGeneratorKey{})
	require.NoError(t, err)
	t.Cleanup(func() { cm.Close() })
	rcmgr := &countingRcmgr{}
	// A long handshake timeout, so that it never closes a connection in these tests.
	tr, err := New(key, nil, cm, nil, rcmgr, WithHandshakeTimeout(time.Minute))
	require.NoError(t, err)
	t.Cleanup(func() { tr.(interface{ Close() error }).Close() })
	ln, err := tr.Listen(ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1/webtransport"))
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	p, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { p.Close() })
	qconn, err := quic.Dial(context.Background(), p, ln.Addr(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	)
	require.NoError(t, err)
	t.Cleanup(func() { qconn.CloseWithError(0, "") })
	cc, err := (&webtransport.Transport{}).NewClientConn(qconn)
	require.NoError(t, err)
	return ln, serverID, rcmgr, qconn, cc
}

func openSession(cc *webtransport.ClientConn, ln tpt.Listener) (*webtransport.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rsp, sess, err := cc.Dial(ctx, fmt.Sprintf("https://%s%s?type=noise", ln.Addr(), webtransportHTTPEndpoint), nil)
	if err != nil {
		return nil, err
	}
	if rsp.StatusCode < 200 || rsp.StatusCode > 299 {
		return nil, fmt.Errorf("status %d", rsp.StatusCode)
	}
	return sess, nil
}

// A session that fails the handshake releases the connection's scope, so the
// QUIC connection has to be closed with it.
func TestFailedSessionClosesConnection(t *testing.T) {
	ln, _, rcmgr, qconn, cc := sessionTestSetup(t)

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	str, err := sess.OpenStreamSync(context.Background())
	require.NoError(t, err)
	_, err = str.Write([]byte{0, 4, 'j', 'u', 'n', 'k'}) // not a Noise handshake message
	require.NoError(t, err)

	select {
	case <-qconn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("connection still open after its session failed the handshake")
	}
	_, err = openSession(cc, ln)
	require.Error(t, err, "second session accepted on a connection whose scope was released")
	require.EqualValues(t, 1, rcmgr.opened.Load())
	require.EqualValues(t, 1, rcmgr.done.Load())
}

// A second session on a connection that already carries one is refused, and
// refusing it doesn't release the scope of the established connection.
func TestSecondSessionOnConnectionRefused(t *testing.T) {
	ln, serverID, rcmgr, qconn, cc := sessionTestSetup(t)

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	str, err := sess.OpenStreamSync(context.Background())
	require.NoError(t, err)
	clientKey, _, err := ic.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	n, err := noise.New(noise.ID, clientKey, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = n.SecureOutbound(ctx, webtransportStream{Stream: str, wsess: sess}, serverID)
	require.NoError(t, err)

	accepted := make(chan tpt.CapableConn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	var conn tpt.CapableConn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("first session not accepted")
	}

	_, err = openSession(cc, ln)
	require.ErrorContains(t, err, "409", "second session on the same connection wasn't refused")
	// Give a wrong release time to happen before checking.
	time.Sleep(100 * time.Millisecond)
	require.EqualValues(t, 0, rcmgr.done.Load(), "scope of the established connection was released")
	require.NoError(t, qconn.Context().Err(), "established connection was closed")
	require.False(t, conn.IsClosed())

	require.NoError(t, conn.Close())
	require.EqualValues(t, 1, rcmgr.opened.Load())
	require.EqualValues(t, 1, rcmgr.done.Load())
}
