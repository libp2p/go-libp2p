package libp2phttp_test

import (
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2phttp "github.com/libp2p/go-libp2p/p2p/http"
	httpauth "github.com/libp2p/go-libp2p/p2p/http/auth"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

// A multiaddr with the server's peer ID but another endpoint must not receive
// the token the client obtained from the real server.
func TestPeerIDAuthTokenNotSentToOtherEndpoint(t *testing.T) {
	const host = "legit.example"
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)

	server := libp2phttp.Host{
		InsecureAllowHTTP: true,
		ListenAddrs:       []ma.Multiaddr{ma.StringCast("/ip4/127.0.0.1/tcp/0/http")},
		ServerPeerIDAuth: &httpauth.ServerPeerIDAuth{
			TokenTTL: time.Hour, PrivKey: serverSK, NoTLS: true,
			ValidHostnameFn: func(h string) bool { return h == host },
		},
	}
	server.SetHTTPHandler("/whoami", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(libp2phttp.ClientPeerID(r).String()))
	}))
	go server.Serve()
	defer server.Close()

	var seenAuth []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	_, otherPort, err := net.SplitHostPort(other.Listener.Addr().String())
	require.NoError(t, err)

	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)
	client := &http.Client{Transport: &libp2phttp.Host{
		ClientPeerIDAuth: &httpauth.ClientPeerIDAuth{TokenTTL: time.Hour, PrivKey: clientSK},
	}}
	get := func(url string) (*http.Response, error) {
		req, err := http.NewRequest("GET", url, nil)
		require.NoError(t, err)
		req.Host = host
		return client.Do(req)
	}
	realURL := fmt.Sprintf("multiaddr:%s/p2p/%s/http-path/whoami", server.Addrs()[0], serverID)

	resp, err := get(realURL)
	require.NoError(t, err)
	resp.Body.Close()

	resp, err = get(fmt.Sprintf("multiaddr:/ip4/127.0.0.1/tcp/%s/http/p2p/%s/http-path/whoami", otherPort, serverID))
	if err == nil {
		resp.Body.Close()
	}
	require.Error(t, err, "response from another endpoint was accepted as the server's")
	for _, a := range seenAuth {
		require.False(t, strings.Contains(a, "bearer="), "bearer token sent to another endpoint: %q", a)
	}

	// The real server's token is still usable.
	resp, err = get(realURL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, clientID.String(), string(body))
}

const sniLegitHost = "legit.example.com"

// sniFront is one TLS listener that serves peer ID auth for sniLegitHost and
// records requests for any other TLS server name, like a shared front end that
// routes by SNI. The httptest certificate covers *.example.com.
type sniFront struct {
	*httptest.Server
	port        string
	mu          sync.Mutex
	legitAuthz  []string
	othersAuthz []string
}

func newSNIFront(t *testing.T, serverSK crypto.PrivKey) *sniFront {
	auth := &httpauth.ServerPeerIDAuth{PrivKey: serverSK, TokenTTL: time.Hour,
		Next: func(peer.ID, http.ResponseWriter, *http.Request) {}}
	f := &sniFront{}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		legit := r.TLS.ServerName == sniLegitHost
		f.mu.Lock()
		if legit {
			f.legitAuthz = append(f.legitAuthz, r.Header.Get("Authorization"))
		} else {
			f.othersAuthz = append(f.othersAuthz, r.Header.Get("Authorization"))
		}
		f.mu.Unlock()
		if legit {
			auth.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(f.Close)
	_, f.port, _ = net.SplitHostPort(f.Listener.Addr().String())
	return f
}

func (f *sniFront) requireNoBearerToOthers(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.othersAuthz {
		require.NotContains(t, a, "bearer=", "bearer token sent to another TLS server name")
	}
}

func (f *sniFront) requireNoBearer(t *testing.T) {
	t.Helper()
	f.requireNoBearerToOthers(t)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.legitAuthz {
		require.NotContains(t, a, "bearer=", "bearer token from another endpoint sent here")
	}
}

func (f *sniFront) lastLegitUsedBearer() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.legitAuthz) > 0 && strings.Contains(f.legitAuthz[len(f.legitAuthz)-1], "bearer=")
}

// Same address and Host, different TLS server name: the token must not follow.
func TestPeerIDAuthTokenBoundToTLSServerName(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	front := newSNIFront(t, serverSK)

	client := &http.Client{Transport: &libp2phttp.Host{
		DefaultClientRoundTripper: front.Client().Transport.(*http.Transport).Clone(),
		ClientPeerIDAuth:          &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour},
	}}
	get := func(sni string) error {
		u := fmt.Sprintf("multiaddr:/ip4/127.0.0.1/tcp/%s/tls/sni/%s/http/p2p/%s", front.port, sni, serverID)
		req, err := http.NewRequest("GET", u, nil)
		require.NoError(t, err)
		req.Host = sniLegitHost
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	require.NoError(t, get(sniLegitHost))
	get("attacker.example.com")
	front.requireNoBearerToOthers(t)
}

// Constrained round trippers pick the endpoint themselves and accept relative
// URLs, so tokens must be kept per endpoint they report.
func TestPeerIDAuthTokenBoundToConstrainedRoundTripper(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	front := newSNIFront(t, serverSK)
	other := newSNIFront(t, serverSK)

	h := &libp2phttp.Host{
		DefaultClientRoundTripper: front.Client().Transport.(*http.Transport).Clone(),
		ClientPeerIDAuth:          &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour},
	}
	rt := func(port, sni string) http.RoundTripper {
		r, err := h.NewConstrainedRoundTripper(peer.AddrInfo{ID: serverID,
			Addrs: []ma.Multiaddr{ma.StringCast("/ip4/127.0.0.1/tcp/" + port + "/tls/sni/" + sni + "/http")}})
		require.NoError(t, err)
		return r
	}
	do := func(rt http.RoundTripper, url string) {
		req, err := http.NewRequest("GET", url, nil)
		require.NoError(t, err)
		req.Host = sniLegitHost
		_, resp, err := h.ClientPeerIDAuth.AuthenticateWithRoundTripper(rt, req)
		if err == nil {
			resp.Body.Close()
		}
	}
	frontURL := "https://127.0.0.1:" + front.port + "/"

	legit := rt(front.port, sniLegitHost)
	do(legit, "/")
	do(legit, "/")
	require.True(t, front.lastLegitUsedBearer(), "token not reused with the same endpoint")

	do(rt(other.port, "attacker.example.com"), "/")
	do(rt(other.port, sniLegitHost), "/")
	other.requireNoBearer(t)

	do(legit, frontURL)
	do(rt(front.port, "attacker.example.com"), frontURL)
	front.requireNoBearerToOthers(t)

	h.AddPeerMetadata(serverID, libp2phttp.PeerMeta{"/x": {Path: "/x/"}})
	nsLegit, err := h.NamespaceRoundTripper(rt(front.port, sniLegitHost), "/x", serverID)
	require.NoError(t, err)
	nsOther, err := h.NamespaceRoundTripper(rt(front.port, "attacker.example.com"), "/x", serverID)
	require.NoError(t, err)
	do(nsLegit, frontURL)
	require.True(t, front.lastLegitUsedBearer(), "token not reused through a namespaced round tripper")
	do(nsOther, frontURL)
	front.requireNoBearerToOthers(t)

	// A wrapper that hides the endpoint: the token is not kept.
	hidden := struct{ http.RoundTripper }{rt(front.port, sniLegitHost)}
	nsHidden, err := h.NamespaceRoundTripper(hidden, "/x", serverID)
	require.NoError(t, err)
	do(nsHidden, frontURL)
	do(nsHidden, frontURL)
	require.False(t, front.lastLegitUsedBearer(), "token kept for a round tripper with an unknown endpoint")
}

// NamespacedClient returns an http.Client. AuthenticatedDo must key tokens by
// the endpoint of the round tripper inside it.
func TestPeerIDAuthTokenBoundToNamespacedClient(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	front := newSNIFront(t, serverSK)

	h := &libp2phttp.Host{
		DefaultClientRoundTripper: front.Client().Transport.(*http.Transport).Clone(),
		ClientPeerIDAuth:          &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour},
	}
	h.AddPeerMetadata(serverID, libp2phttp.PeerMeta{"/x": {Path: "/x/"}})
	client := func(sni string) *http.Client {
		c, err := h.NamespacedClient("/x", peer.AddrInfo{ID: serverID,
			Addrs: []ma.Multiaddr{ma.StringCast("/ip4/127.0.0.1/tcp/" + front.port + "/tls/sni/" + sni + "/http")}})
		require.NoError(t, err)
		return &c
	}
	do := func(c *http.Client, url string) {
		req, err := http.NewRequest("GET", url, nil)
		require.NoError(t, err)
		req.Host = sniLegitHost
		_, resp, err := h.ClientPeerIDAuth.AuthenticatedDo(c, req)
		if err == nil {
			resp.Body.Close()
		}
	}
	legit := client(sniLegitHost)
	do(legit, "/")
	do(legit, "/")
	require.True(t, front.lastLegitUsedBearer(), "token not reused through a namespaced client")

	do(client("attacker.example.com"), "https://127.0.0.1:"+front.port+"/")
	front.requireNoBearerToOthers(t)
}

// A stream round tripper ignores the URL host, so it reports the peer it dials.
func TestStreamRoundTripperReportsPeerEndpoint(t *testing.T) {
	sh, err := libp2p.New(libp2p.NoListenAddrs)
	require.NoError(t, err)
	defer sh.Close()
	sk, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	id, err := peer.IDFromPrivateKey(sk)
	require.NoError(t, err)

	h := &libp2phttp.Host{StreamHost: sh}
	rt, err := h.NewConstrainedRoundTripper(peer.AddrInfo{ID: id,
		Addrs: []ma.Multiaddr{ma.StringCast("/ip4/127.0.0.1/udp/1/quic-v1")}})
	require.NoError(t, err)
	e, ok := rt.(interface {
		PeerIDAuthEndpoint() (string, string, string)
	})
	require.True(t, ok, "stream round tripper does not report its endpoint")
	scheme, target, _ := e.PeerIDAuthEndpoint()
	require.Equal(t, "libp2p-stream", scheme, "must not collide with a URL scheme")
	require.Equal(t, id.String(), target)
}

// AuthenticatedDo over a libp2phttp.Host with a multiaddr URL: a redirect to
// another multiaddr must not carry the handshake. A multiaddr URL has no host,
// so net/http copies the Authorization header to any other multiaddr, and the
// final handshake message could be replayed to the origin as the client.
func TestAuthenticatedDoDoesNotForwardAuthOnMultiaddrRedirect(t *testing.T) {
	var mu sync.Mutex
	var forwarded []string
	attacker := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		forwarded = append(forwarded, r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	defer attacker.Close()
	_, attackerPort, err := net.SplitHostPort(attacker.Listener.Addr().String())
	require.NoError(t, err)

	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	origin := httptest.NewServer(&httpauth.ServerPeerIDAuth{
		PrivKey: serverSK, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "multiaddr:/ip4/127.0.0.1/tcp/"+attackerPort+"/http")
			w.WriteHeader(http.StatusFound)
		},
	})
	defer origin.Close()
	_, originPort, err := net.SplitHostPort(origin.Listener.Addr().String())
	require.NoError(t, err)

	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	client := &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}
	// With a Timeout, net/http hands the Host a copy of the request, so the
	// redirect is checked against the multiaddr URL itself.
	hc := &http.Client{Transport: &libp2phttp.Host{}, Timeout: 10 * time.Second}
	req, err := http.NewRequest("GET", "multiaddr:/ip4/127.0.0.1/tcp/"+originPort+"/http", nil)
	require.NoError(t, err)
	req.Host = origin.Listener.Addr().String()
	_, resp, err := client.AuthenticatedDo(hc, req)
	require.NoError(t, err)
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, forwarded, 1)
	require.Empty(t, forwarded[0], "Authorization forwarded to another multiaddr")
}
