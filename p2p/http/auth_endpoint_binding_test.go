package libp2phttp_test

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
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
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/dir") {
				http.Redirect(w, r, r.URL.Path+"/", http.StatusFound)
			}
		}}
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
	do := func(c *http.Client, url string) peer.ID {
		req, err := http.NewRequest("GET", url, nil)
		require.NoError(t, err)
		req.Host = sniLegitHost
		id, resp, err := h.ClientPeerIDAuth.AuthenticatedDo(c, req)
		if err == nil {
			resp.Body.Close()
		}
		return id
	}
	legit := client(sniLegitHost)
	// The namespaced client fills in the address and path itself. That is not a
	// redirect, and neither is leaving the server, when it redirects /dir to
	// /dir/, so the peer ID is reported.
	require.Equal(t, serverID, do(legit, "/dir"))
	require.Equal(t, serverID, do(legit, "/"))
	require.Equal(t, serverID, do(legit, "/"))
	require.True(t, front.lastLegitUsedBearer(), "token not reused through a namespaced client")

	do(client("attacker.example.com"), "https://127.0.0.1:"+front.port+"/")
	front.requireNoBearerToOthers(t)
}

// libp2phttp's stream round tripper ignores the URL host and dials its peer,
// so a token from one peer must not be sent to another peer that is given the
// same Host.
func TestPeerIDAuthTokenNotSharedBetweenStreamPeers(t *testing.T) {
	clientHost, err := libp2p.New(libp2p.NoListenAddrs)
	require.NoError(t, err)
	defer clientHost.Close()

	type server struct {
		id         peer.ID
		sawBearers int
	}
	var mu sync.Mutex
	newServer := func() *server {
		sh, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1"))
		require.NoError(t, err)
		sk, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		s := &server{id: sh.ID()}
		auth := &httpauth.ServerPeerIDAuth{PrivKey: sk, TokenTTL: time.Hour, NoTLS: true,
			ValidHostnameFn: func(string) bool { return true },
			Next:            func(_ peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }}
		h := &libp2phttp.Host{StreamHost: sh}
		h.SetHTTPHandler("/x", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get("Authorization"), "bearer=") {
				mu.Lock()
				s.sawBearers++
				mu.Unlock()
			}
			auth.ServeHTTP(w, r)
		}))
		go h.Serve()
		t.Cleanup(func() { h.Close(); sh.Close() })
		require.NoError(t, clientHost.Connect(t.Context(), peer.AddrInfo{ID: sh.ID(), Addrs: sh.Addrs()}))
		return s
	}
	a, b := newServer(), newServer()

	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	auth := &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}
	h := &libp2phttp.Host{StreamHost: clientHost}
	do := func(to peer.ID) {
		rt, err := h.NewConstrainedRoundTripper(peer.AddrInfo{ID: to})
		require.NoError(t, err)
		req, err := http.NewRequest("GET", "/x", nil)
		require.NoError(t, err)
		req.Host = "svc.example"
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		_, resp, err := auth.AuthenticatedDo(&http.Client{Transport: rt}, req)
		require.NoError(t, err)
		resp.Body.Close()
	}
	do(a.id)
	do(a.id)
	do(b.id)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, a.sawBearers, "token not reused with the same peer")
	require.Zero(t, b.sawBearers, "token for one peer sent to another")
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

// Same TLS endpoint (the standard https port) reached first by the multiaddr
// path and then by https URL: the token obtained over the multiaddr is reused
// for the URL request, so the authenticated handler runs and a public page on
// the same server is served. Gating on the request's endpoint without matching
// the two key shapes would send the URL request unauthenticated (401/empty).
func TestHostRoundTripReusesTokenForSameEndpoint(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)

	var mu sync.Mutex
	var publicAuthz []string
	auth := &httpauth.ServerPeerIDAuth{PrivKey: serverSK, TokenTTL: time.Hour,
		Next: func(p peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "authed:"+p.String()) }}
	mux := http.NewServeMux()
	mux.HandleFunc("/public", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		publicAuthz = append(publicAuthz, r.Header.Get("Authorization"))
		mu.Unlock()
		io.WriteString(w, "public")
	})
	mux.Handle("/", auth)
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			if addr == "example.com:443" {
				return d.DialContext(ctx, network, srv.Listener.Addr().String())
			}
			return nil, fmt.Errorf("unexpected dial %s", addr)
		}}
	h := &libp2phttp.Host{DefaultClientRoundTripper: tr,
		ClientPeerIDAuth: &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}}
	hc := &http.Client{Transport: h}

	// Bootstrap over the multiaddr (tcp/443, the same endpoint as the https URL).
	req, err := http.NewRequest("GET", fmt.Sprintf("multiaddr:/dns/example.com/tcp/443/tls/http/p2p/%s", serverID), nil)
	require.NoError(t, err)
	req.Host = "example.com"
	resp, err := hc.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	// A public page on the same server is served right after the bootstrap. The
	// multiaddr token is reused for it (the same server, so not a cross-endpoint
	// leak), rather than a handshake that the public page can't answer.
	resp, err = hc.Get("https://example.com/public")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "public", string(body))

	// The authenticated handler is reached by https URL, with the client's peer ID.
	resp, err = hc.Get("https://example.com/")
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "authed:"+clientID.String(), string(body))
	require.Equal(t, serverID, libp2phttp.ServerPeerID(resp))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, publicAuthz, 1)
	require.Contains(t, publicAuthz[0], "bearer=", "the multiaddr token is reused for the public page")
}

// A request to a different endpoint on the same host, for which no token was
// obtained, is sent unauthenticated rather than triggering a handshake that
// would fail against an endpoint that doesn't speak peer ID auth.
func TestHostRoundTripUnauthenticatedForOtherEndpoint(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)

	var mu sync.Mutex
	var otherAuthz []string
	auth := &httpauth.ServerPeerIDAuth{PrivKey: serverSK, TokenTTL: time.Hour,
		Next: func(_ peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "authed") }}
	// The :8443 endpoint is a plain page that does not speak auth.
	other := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherAuthz = append(otherAuthz, r.Header.Get("Authorization"))
		mu.Unlock()
		io.WriteString(w, "other")
	})
	authSrv := httptest.NewTLSServer(auth)
	defer authSrv.Close()
	otherSrv := httptest.NewTLSServer(other)
	defer otherSrv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(authSrv.Certificate())
	pool.AddCert(otherSrv.Certificate())
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			switch addr {
			case "example.com:443":
				return d.DialContext(ctx, network, authSrv.Listener.Addr().String())
			case "example.com:8443":
				return d.DialContext(ctx, network, otherSrv.Listener.Addr().String())
			}
			return nil, fmt.Errorf("unexpected dial %s", addr)
		}}
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	h := &libp2phttp.Host{DefaultClientRoundTripper: tr,
		ClientPeerIDAuth: &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}}
	hc := &http.Client{Transport: h}
	req, err := http.NewRequest("GET", fmt.Sprintf("multiaddr:/dns/example.com/tcp/443/tls/http/p2p/%s", serverID), nil)
	require.NoError(t, err)
	req.Host = "example.com"
	resp, err := hc.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	// The other endpoint (:8443) was never authenticated and holds no token.
	// Host is the same as the token's, so only an endpoint-aware gate keeps the
	// token off it; the hostname-wide gate would run a handshake here and fail.
	other8443, err := http.NewRequest("GET", "https://example.com:8443/x", nil)
	require.NoError(t, err)
	other8443.Host = "example.com"
	resp, err = hc.Do(other8443)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "other", string(body))
	require.Empty(t, libp2phttp.ServerPeerID(resp))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, otherAuthz, 1)
	require.Empty(t, otherAuthz[0], "token must not be sent to another endpoint")
}

// The token is sent on a copy of the request. Left on the caller's request, it
// would go to whatever server the app sends that request to next.
func TestPeerIDAuthTokenNotLeftOnReusedRequest(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)
	a := httptest.NewTLSServer(&httpauth.ServerPeerIDAuth{PrivKey: serverSK, TokenTTL: time.Hour,
		Next: func(p peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, p.String()) }})
	defer a.Close()
	var mu sync.Mutex
	var atB []string
	b := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		atB = append(atB, r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	defer b.Close()
	tr := a.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		to := a.Listener.Addr().String()
		if addr == "b.example.com:443" {
			to = b.Listener.Addr().String()
		}
		var d net.Dialer
		return d.DialContext(ctx, network, to)
	}
	auth := &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}
	client := &http.Client{Transport: &libp2phttp.Host{DefaultClientRoundTripper: tr, ClientPeerIDAuth: auth}}

	req, err := http.NewRequest("GET", "https://a.example.com/", nil)
	require.NoError(t, err)
	_, resp, err := auth.AuthenticatedDo(client, req)
	require.NoError(t, err)
	resp.Body.Close()
	// The token is reused with the same server.
	resp, err = client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, clientID.String(), string(body))

	// The app sends the same request to another server.
	req.URL.Host = "b.example.com"
	req.Host = "b.example.com"
	resp, err = client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, atB, 1)
	require.NotContains(t, atB[0], "bearer=", "token left on the request was sent to another server")
}

type nestedRoundTripper func(*http.Request) (*http.Response, error)

func (f nestedRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An outer client follows a redirect to an http multiaddr, and each hop runs
// AuthenticatedDo through an inner client with a Timeout over libp2phttp.Host.
// The hop request was made by the outer client's redirect, and the inner
// client copies it; neither makes the hop look like a redirect the inner
// client followed.
func TestAuthenticatedDoNestedClientMultiaddrHop(t *testing.T) {
	newServer := func(next func(peer.ID, http.ResponseWriter, *http.Request)) *httptest.Server {
		k, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		s := httptest.NewServer(&httpauth.ServerPeerIDAuth{PrivKey: k, TokenTTL: time.Hour, NoTLS: true,
			ValidHostnameFn: func(string) bool { return true }, Next: next})
		t.Cleanup(s.Close)
		return s
	}
	b := newServer(func(_ peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "b") })
	_, bPort, err := net.SplitHostPort(b.Listener.Addr().String())
	require.NoError(t, err)
	a := newServer(func(_ peer.ID, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "multiaddr:/ip4/127.0.0.1/tcp/"+bPort+"/http")
		w.WriteHeader(http.StatusFound)
	})

	ck, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	client := &httpauth.ClientPeerIDAuth{PrivKey: ck}
	inner := &http.Client{Transport: &libp2phttp.Host{}, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var hops int
	outer := &http.Client{Transport: nestedRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Host == "" {
			r.Host = r.URL.Host
			if r.URL.Scheme == "multiaddr" {
				r.Host = b.Listener.Addr().String()
			}
		}
		id, resp, err := client.AuthenticatedDo(inner, r)
		if err == nil {
			require.NotEmpty(t, id, "hop %s", r.URL)
		}
		hops++
		return resp, err
	})}
	resp, err := outer.Get(a.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "b", string(body))
	require.Equal(t, 2, hops)
}

// An https multiaddr with a peer ID authenticates without the app setting
// req.Host. The server only accepts a Host equal to the TLS server name, so the
// default Host must be that name and not host:port.
func TestPeerIDAuthHTTPSMultiaddrDefaultHost(t *testing.T) {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)

	// httptest's certificate is valid for example.com.
	srv := httptest.NewTLSServer(&httpauth.ServerPeerIDAuth{PrivKey: serverSK, TokenTTL: time.Hour,
		ValidHostnameFn: func(h string) bool { return h == "example.com" },
		Next:            func(p peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "authed:"+p.String()) }})
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "example.com:443" {
				addr = srv.Listener.Addr().String()
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}}

	for _, tc := range []struct{ name, addr string }{
		{"dns name", "/dns/example.com/tcp/443/tls/http"},
		{"ip with sni", "/ip4/127.0.0.1/tcp/" + port + "/tls/sni/example.com/http"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := &http.Client{Transport: &libp2phttp.Host{DefaultClientRoundTripper: tr,
				ClientPeerIDAuth: &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}}}
			req, err := http.NewRequest("GET", fmt.Sprintf("multiaddr:%s/p2p/%s", tc.addr, serverID), nil)
			require.NoError(t, err)
			resp, err := hc.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "authed:"+clientID.String(), string(body))
			require.Equal(t, serverID, libp2phttp.ServerPeerID(resp))
		})
	}
}
