package libp2pwebtransport

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/connmgr"
	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	tpt "github.com/libp2p/go-libp2p/core/transport"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/quicreuse"

	ma "github.com/multiformats/go-multiaddr"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
	"github.com/stretchr/testify/assert"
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
func sessionTestSetup(t *testing.T, rcmgr network.ResourceManager, gater connmgr.ConnectionGater, opts ...quicreuse.Option) (tpt.Listener, peer.ID, *quic.Conn, *webtransport.ClientConn) {
	t.Helper()
	key, _, err := ic.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(key)
	require.NoError(t, err)
	cm, err := quicreuse.NewConnManager(quic.StatelessResetKey{}, quic.TokenGeneratorKey{}, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { cm.Close() })
	tr, err := New(key, nil, cm, gater, rcmgr)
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
		&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true, RequireStreamCreditRelease: true},
	)
	require.NoError(t, err)
	t.Cleanup(func() { qconn.CloseWithError(0, "") })
	// Advertise session flow control. webtransport-go only lets a client that
	// does so run more than one session on a connection.
	cc, err := (&webtransport.Transport{
		Config: &webtransport.Config{MaxIncomingStreams: 100, MaxIncomingUniStreams: 100, MaxIncomingData: 1 << 20},
	}).NewClientConn(qconn)
	require.NoError(t, err)
	return ln, serverID, qconn, cc
}

// connContextSetup is sessionTestSetup with a real resource manager and the
// connection scope attached by quicreuse.ConnContext, as libp2p.New sets it up.
// The returned function reports the inbound connections the resource manager
// accounts for.
func connContextSetup(t *testing.T) (tpt.Listener, peer.ID, *quic.Conn, *webtransport.ClientConn, func() int) {
	t.Helper()
	rm, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(rcmgr.InfiniteLimits))
	require.NoError(t, err)
	t.Cleanup(func() { rm.Close() })
	ln, serverID, qconn, cc := sessionTestSetup(t, rm, nil, quicreuse.ConnContext(func(ctx context.Context, info *quic.ClientInfo) (context.Context, error) {
		addr, err := quicreuse.ToQuicMultiaddr(info.RemoteAddr, quic.Version1)
		if err != nil {
			return ctx, err
		}
		scope, err := rm.OpenConnection(network.DirInbound, false, addr)
		if err != nil {
			return ctx, err
		}
		context.AfterFunc(ctx, scope.Done)
		return network.WithConnManagementScope(ctx, scope), nil
	}))
	inbound := func() int {
		var n int
		rm.ViewSystem(func(s network.ResourceScope) error {
			n = s.Stat().NumConnsInbound
			return nil
		})
		return n
	}
	require.Equal(t, 1, inbound())
	return ln, serverID, qconn, cc, inbound
}

// establish completes the Noise handshake on sess and returns the connection
// the listener accepts for it.
func establish(t *testing.T, sess *webtransport.Session, ln tpt.Listener, serverID peer.ID) tpt.CapableConn {
	t.Helper()
	secure(t, sess, serverID)

	accepted := make(chan tpt.CapableConn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	select {
	case conn := <-accepted:
		return conn
	case <-time.After(5 * time.Second):
		t.Fatal("session not accepted")
		return nil
	}
}

// secure runs the client side of the Noise handshake on sess.
func secure(t *testing.T, sess *webtransport.Session, serverID peer.ID) {
	t.Helper()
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
}

// failHandshake makes the server's Noise handshake on sess fail.
func failHandshake(t *testing.T, sess *webtransport.Session) {
	t.Helper()
	str, err := sess.OpenStreamSync(context.Background())
	require.NoError(t, err)
	_, err = str.Write([]byte{0, 4, 'j', 'u', 'n', 'k'}) // not a Noise handshake message
	require.NoError(t, err)
}

// get sends a plain GET for the WebTransport endpoint, which can't be upgraded.
func get(cc *webtransport.ClientConn, ln tpt.Listener) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://%s%s?type=noise", ln.Addr(), webtransportHTTPEndpoint), nil)
	if err != nil {
		return 0, err
	}
	rsp, err := cc.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	rsp.Body.Close()
	return rsp.StatusCode, nil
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
	rcmgr := &countingRcmgr{}
	ln, _, qconn, cc := sessionTestSetup(t, rcmgr, nil)

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	failHandshake(t, sess)

	// Well under the 10s handshake timeout, which would close it as well.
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
	rcmgr := &countingRcmgr{}
	ln, serverID, qconn, cc := sessionTestSetup(t, rcmgr, nil)

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	conn := establish(t, sess, ln, serverID)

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

// With quicreuse.ConnContext the scope belongs to the QUIC connection. A
// request that fails on a connection carrying an established session must not
// release it.
func TestConnScopeKeptAfterFailedRequestOnEstablishedConn(t *testing.T) {
	ln, serverID, qconn, cc, inbound := connContextSetup(t)

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	conn := establish(t, sess, ln, serverID)

	status, err := get(cc, ln)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, status)
	_, err = openSession(cc, ln)
	assert.ErrorContains(t, err, "409")
	// Give a wrong release time to happen before checking.
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, inbound(), "scope of the established connection was released")
	require.NoError(t, qconn.Context().Err(), "established connection was closed")
	require.False(t, conn.IsClosed())

	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return inbound() == 0 }, 5*time.Second, 10*time.Millisecond)
}

// A request that fails on a fresh connection must not release the
// connection's scope while the connection stays open.
func TestConnScopeKeptWhileConnOpenAfterFailedRequest(t *testing.T) {
	ln, _, qconn, cc, inbound := connContextSetup(t)

	get(cc, ln) // the response may be lost when the server closes the connection

	require.Eventually(t, func() bool { return inbound() == 0 }, 5*time.Second, 10*time.Millisecond)
	// Well under the 10s handshake timeout, which would close it as well.
	select {
	case <-qconn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("scope released, but the connection is still open")
	}
}

// Of two sessions started on one connection only the first is served, so the
// second one can't release the scope the first one uses.
func TestConnScopeKeptWithConcurrentSessions(t *testing.T) {
	ln, serverID, _, cc, inbound := connContextSetup(t)

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	sess2, err := openSession(cc, ln)
	if !assert.ErrorContains(t, err, "409", "second session on the same connection wasn't refused") && sess2 != nil {
		failHandshake(t, sess2)
	}
	conn := establish(t, sess, ln, serverID)
	// Give a wrong release time to happen before checking.
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, inbound(), "established connection isn't accounted for")

	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return inbound() == 0 }, 5*time.Second, 10*time.Millisecond)
}

// refuseSecured refuses every inbound connection once it is secured.
type refuseSecured struct{ connmgr.ConnectionGater }

func (refuseSecured) InterceptAccept(network.ConnMultiaddrs) bool { return true }
func (refuseSecured) InterceptSecured(network.Direction, peer.ID, network.ConnMultiaddrs) bool {
	return false
}

// A session the gater refuses closes its QUIC connection with the gating error code.
func TestGatedSessionClosesConnectionWithGatingCode(t *testing.T) {
	ln, serverID, qconn, cc := sessionTestSetup(t, &network.NullResourceManager{}, refuseSecured{})

	sess, err := openSession(cc, ln)
	require.NoError(t, err)
	secure(t, sess, serverID)

	select {
	case <-qconn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("connection still open after the gater refused its session")
	}
	var appErr *quic.ApplicationError
	require.ErrorAs(t, context.Cause(qconn.Context()), &appErr)
	require.True(t, appErr.Remote)
	require.EqualValues(t, errorCodeConnectionGating, appErr.ErrorCode)
}
