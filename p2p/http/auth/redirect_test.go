package httppeeridauth

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

// A bearer token obtained from one endpoint must not be forwarded, by the
// http.Client's own redirect following, to a different endpoint: another host,
// a subdomain, the same host over plain http, or a different port. That holds
// for every hop of a chain, since net/http copies the original request's
// headers again on each one.
func TestAuthenticatedDoDoesNotLeakTokenOnRedirect(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	// A separate endpoint that records any Authorization it receives, and
	// redirects /hop to itself.
	var mu sync.Mutex
	var leaked []string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		leaked = append(leaked, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.URL.Path == "/hop" {
			http.Redirect(w, r, "/", http.StatusFound)
		}
	}))
	defer sink.Close()
	sinkHost := sink.Listener.Addr().String()

	// The authenticated origin. Any path under /redirect/ 302s to the sink.
	auth := &ServerPeerIDAuth{
		PrivKey: serverKey, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			if to := r.URL.Query().Get("to"); to != "" {
				http.Redirect(w, r, to, http.StatusFound)
				return
			}
			io.WriteString(w, "ok")
		},
	}
	origin := httptest.NewServer(auth)
	defer origin.Close()

	client := ClientPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour}

	// Obtain a token for the origin.
	warm, _ := http.NewRequest("GET", origin.URL, nil)
	warm.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	_, resp, err := client.AuthenticatedDo(origin.Client(), warm)
	require.NoError(t, err)
	resp.Body.Close()

	for _, target := range []string{
		"http://" + sinkHost + "/",    // different host:port
		"http://" + sinkHost + "/hop", // origin -> sink -> sink
	} {
		mu.Lock()
		leaked = nil
		mu.Unlock()
		req, _ := http.NewRequest("GET", origin.URL+"/x?to="+url.QueryEscape(target), nil)
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		_, resp, err := client.AuthenticatedDo(origin.Client(), req)
		if err == nil {
			resp.Body.Close()
		}
		mu.Lock()
		got := append([]string(nil), leaked...)
		mu.Unlock()
		require.NotEmpty(t, got, "redirect to %s not followed", target)
		for _, a := range got {
			require.NotContains(t, a, "bearer=", "token forwarded to %s on redirect", target)
		}
	}
}

// A redirect that stays on the same endpoint (e.g. a trailing-slash redirect)
// must still carry the token so the request succeeds.
func TestAuthenticatedDoKeepsTokenOnSameEndpointRedirect(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverKey)
	require.NoError(t, err)

	var authedPaths []string
	var mu sync.Mutex
	auth := &ServerPeerIDAuth{
		PrivKey: serverKey, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			authedPaths = append(authedPaths, r.URL.Path)
			mu.Unlock()
			if r.URL.Path == "/dir" {
				http.Redirect(w, r, "/dir/", http.StatusFound)
				return
			}
			io.WriteString(w, "ok")
		},
	}
	origin := httptest.NewServer(auth)
	defer origin.Close()

	client := ClientPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour}
	warm, _ := http.NewRequest("GET", origin.URL, nil)
	warm.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	_, resp, err := client.AuthenticatedDo(origin.Client(), warm)
	require.NoError(t, err)
	resp.Body.Close()

	req, _ := http.NewRequest("GET", origin.URL+"/dir", nil)
	req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	id, resp, err := client.AuthenticatedDo(origin.Client(), req)
	require.NoError(t, err)
	require.Equal(t, serverID, id)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", string(body))
	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, authedPaths, "/dir/", "same-endpoint redirect target was not authenticated")
}

// The caller's own CheckRedirect is preserved.
func TestAuthenticatedDoKeepsUserCheckRedirect(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	auth := &ServerPeerIDAuth{
		PrivKey: serverKey, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/r" {
				http.Redirect(w, r, "/dir/", http.StatusFound)
				return
			}
			io.WriteString(w, "ok")
		},
	}
	origin := httptest.NewServer(auth)
	defer origin.Close()

	c := origin.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client := ClientPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour}
	warm, _ := http.NewRequest("GET", origin.URL, nil)
	warm.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	_, resp, err := client.AuthenticatedDo(c, warm)
	require.NoError(t, err)
	resp.Body.Close()

	req, _ := http.NewRequest("GET", origin.URL+"/r", nil)
	req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	id, resp, err := client.AuthenticatedDo(c, req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode, "user CheckRedirect (ErrUseLastResponse) was not honored")
	require.NotEmpty(t, id, "the redirect response itself came from the server")
}

// A server that redirects to itself forever must still be stopped after 10
// redirects, as net/http does when no CheckRedirect is set.
func TestAuthenticatedDoKeepsDefaultRedirectLimit(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	auth := &ServerPeerIDAuth{
		PrivKey: mustKey(t), TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/loop" {
				mu.Lock()
				hits++
				mu.Unlock()
				http.Redirect(w, r, "/loop", http.StatusFound)
				return
			}
			io.WriteString(w, "ok")
		},
	}
	origin := httptest.NewServer(auth)
	defer origin.Close()

	client := ClientPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour}
	warm, _ := http.NewRequest("GET", origin.URL, nil)
	_, resp, err := client.AuthenticatedDo(origin.Client(), warm)
	require.NoError(t, err)
	resp.Body.Close()

	// Without the limit this loops until the deadline instead of hanging the test.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", origin.URL+"/loop", nil)
	_, _, err = client.AuthenticatedDo(origin.Client(), req)
	require.ErrorContains(t, err, "stopped after 10 redirects")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 10, hits)
}

// newRedirectingOrigin starts a server whose authenticated paths reply "origin",
// except /away, which redirects to another server, /away2, which does the
// same through one more redirect on that server, /away-userinfo, which does it
// with credentials in the URL, /topub, which redirects to a public page on the
// same server, outside the auth handler, and /roundtrip, which goes to the other
// server and is sent back to that public page.
func newRedirectingOrigin(t *testing.T) (*httptest.Server, peer.ID) {
	var originURL string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hop":
			http.Redirect(w, r, "/", http.StatusFound)
		case "/back":
			http.Redirect(w, r, originURL+"/public/x", http.StatusFound)
		default:
			io.WriteString(w, "other")
		}
	}))
	t.Cleanup(other.Close)
	serverKey := mustKey(t)
	serverID, err := peer.IDFromPrivateKey(serverKey)
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("/public/", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "public") })
	mux.Handle("/", &ServerPeerIDAuth{
		PrivKey: serverKey, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/away":
				http.Redirect(w, r, other.URL, http.StatusFound)
			case "/away2":
				http.Redirect(w, r, other.URL+"/hop", http.StatusFound)
			case "/away-userinfo":
				// net/http adds Basic auth for the userinfo after CheckRedirect.
				http.Redirect(w, r, "http://x:y@"+other.Listener.Addr().String()+"/", http.StatusFound)
			case "/topub":
				http.Redirect(w, r, "/public/x", http.StatusFound)
			case "/roundtrip":
				http.Redirect(w, r, other.URL+"/back", http.StatusFound)
			default:
				io.WriteString(w, "origin")
			}
		},
	})
	origin := httptest.NewServer(mux)
	t.Cleanup(origin.Close)
	originURL = origin.URL
	return origin, serverID
}

func authenticatedGet(t *testing.T, client *ClientPeerIDAuth, origin *httptest.Server, path string) (peer.ID, int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", origin.URL+path, nil)
	require.NoError(t, err)
	id, resp, err := client.AuthenticatedDo(origin.Client(), req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return id, resp.StatusCode, string(body)
}

// When a client's first request is redirected away from the auth handler, the
// server's bearer token is lost with the redirect response. The client must
// not cache an empty token: the server rejects it with 400, which the client
// never retries, so every later request to that server would fail.
func TestAuthenticatedDoRedirectedFirstRequestKeepsClientUsable(t *testing.T) {
	origin, serverID := newRedirectingOrigin(t)
	for _, first := range []string{"/away", "/topub"} {
		t.Run(first, func(t *testing.T) {
			client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
			authenticatedGet(t, client, origin, first)
			id, status, body := authenticatedGet(t, client, origin, "/")
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, "origin", body)
			require.Equal(t, serverID, id)
		})
	}
}

// A response that comes from another server after a redirect was never
// authenticated, so AuthenticatedDo must not report the origin's peer ID for
// it, whether the request ran the handshake or used a cached token. A redirect
// that stays on the endpoint keeps it.
func TestAuthenticatedDoNoPeerIDAfterRedirectToAnotherEndpoint(t *testing.T) {
	origin, serverID := newRedirectingOrigin(t)

	fresh := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	id, _, body := authenticatedGet(t, fresh, origin, "/away")
	require.Equal(t, "other", body)
	require.Empty(t, id, "handshake path")

	warm := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	id, _, _ = authenticatedGet(t, warm, origin, "/")
	require.Equal(t, serverID, id)
	id, _, body = authenticatedGet(t, warm, origin, "/away")
	require.Equal(t, "other", body)
	require.Empty(t, id, "cached token path")
	id, _, body = authenticatedGet(t, warm, origin, "/away2")
	require.Equal(t, "other", body)
	require.Empty(t, id, "two hops on the other server")
	id, _, body = authenticatedGet(t, warm, origin, "/away-userinfo")
	require.Equal(t, "other", body)
	require.Empty(t, id, "redirect with userinfo")
	id, _, body = authenticatedGet(t, warm, origin, "/topub")
	require.Equal(t, "public", body)
	require.Equal(t, serverID, id, "same endpoint")
	id, _, body = authenticatedGet(t, warm, origin, "/roundtrip")
	require.Equal(t, "public", body)
	require.Equal(t, serverID, id, "sent back to the endpoint")

	// An app that follows redirects itself gets the origin's redirect, which
	// the origin did send.
	noFollow := origin.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequest("GET", origin.URL+"/away", nil)
	require.NoError(t, err)
	id, resp, err := warm.AuthenticatedDo(noFollow, req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Equal(t, serverID, id, "redirect not followed")
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// AuthenticatedDo works with a transport that doesn't set resp.Request, e.g.
// one that serves the request in process.
func TestAuthenticatedDoTransportWithoutResponseRequest(t *testing.T) {
	serverKey := mustKey(t)
	serverID, err := peer.IDFromPrivateKey(serverKey)
	require.NoError(t, err)
	auth := &ServerPeerIDAuth{PrivKey: serverKey, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true }}
	hc := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		auth.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	for range 2 { // handshake, then cached token
		req, err := http.NewRequest("GET", "http://h.example/", nil)
		require.NoError(t, err)
		id, resp, err := client.AuthenticatedDo(hc, req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, serverID, id)
	}
}

// AuthenticatedDo may itself run inside another client's redirect chain, as
// the transport of an outer http.Client. Each hop is its own call and must
// report the server that answered it.
func TestAuthenticatedDoAsTransportOfRedirectingClient(t *testing.T) {
	newServer := func(next func(peer.ID, http.ResponseWriter, *http.Request)) (*httptest.Server, peer.ID) {
		k := mustKey(t)
		id, err := peer.IDFromPrivateKey(k)
		require.NoError(t, err)
		s := httptest.NewServer(&ServerPeerIDAuth{PrivKey: k, TokenTTL: time.Hour, NoTLS: true,
			ValidHostnameFn: func(string) bool { return true }, Next: next})
		t.Cleanup(s.Close)
		return s, id
	}
	b, bID := newServer(func(_ peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "b") })
	a, aID := newServer(func(_ peer.ID, w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, b.URL, http.StatusFound) })

	client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	inner := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var got []peer.ID
	outer := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Host == "" {
			r.Host = r.URL.Host
		}
		id, resp, err := client.AuthenticatedDo(inner, r)
		got = append(got, id)
		return resp, err
	})}
	for range 2 { // handshake, then cached token
		got = nil
		req, err := http.NewRequest("GET", a.URL, nil)
		require.NoError(t, err)
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		resp, err := outer.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, []peer.ID{aID, bID}, got)
	}
}

func TestSameAuthEndpoint(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://h.example/x", "https://h.example/y", true},
		{"https://h.example/x", "https://h.example:443/y", true},
		{"https://h.example/x", "http://h.example/y", false},
		{"https://h.example/x", "https://h.example:8443/y", false},
		{"https://h.example/x", "https://sub.h.example/y", false},
		{"http://h.example/x", "http://h.example:80/y", true},
		// A pure scheme downgrade on the same host and port is a different endpoint.
		{"https://h.example:8443/x", "http://h.example:8443/y", false},
		// A multiaddr URL has no host, so two of them can't be told apart.
		{"multiaddr:/ip4/1.2.3.4/tcp/80/http", "multiaddr:/ip4/6.6.6.6/tcp/80/http", false},
		{"multiaddr:/ip4/1.2.3.4/tcp/80/http", "multiaddr:/ip4/1.2.3.4/tcp/80/http", false},
		// Relative URLs, as with libp2phttp's stream round tripper, which
		// always dials the same peer.
		{"/x", "/y", true},
	} {
		ua, _ := url.Parse(tc.a)
		ub, _ := url.Parse(tc.b)
		require.Equal(t, tc.same, sameAuthEndpoint(ua, ub), "%s vs %s", tc.a, tc.b)
	}
}

func mustKey(t *testing.T) crypto.PrivKey {
	t.Helper()
	k, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	return k
}

// A 401 that comes from another endpoint after a redirect is not a rejection of
// the cached token. It is returned as it is: the token is kept, and the client
// doesn't answer the other server's challenge back to the origin.
func TestAuthenticatedDo401FromOtherEndpointKeepsToken(t *testing.T) {
	otherAuth := &ServerPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true }}
	var otherAuthz atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherAuthz.Store(r.Header.Get("Authorization"))
		otherAuth.ServeHTTP(w, r)
	}))
	defer other.Close()
	originAuth := &ServerPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/away" {
				http.Redirect(w, r, other.URL+"/", http.StatusFound)
				return
			}
			io.WriteString(w, "ok")
		}}
	var originHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		originAuth.ServeHTTP(w, r)
	}))
	defer origin.Close()

	client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	get := func(path string) (peer.ID, int, error) {
		req, err := http.NewRequest("GET", origin.URL+path, nil)
		require.NoError(t, err)
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		id, resp, err := client.AuthenticatedDo(origin.Client(), req)
		if resp == nil {
			return id, 0, err
		}
		resp.Body.Close()
		return id, resp.StatusCode, err
	}
	_, st, err := get("/")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, st)

	originHits.Store(0)
	id, st, err := get("/away")
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, st, "the other server's 401 is returned as it is")
	require.Empty(t, id)
	require.EqualValues(t, 1, originHits.Load(), "no handshake is run back through the origin")
	require.Empty(t, otherAuthz.Load(), "the other server never gets the origin's credentials")

	originHits.Store(0)
	id, st, err = get("/")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, st)
	require.NotEmpty(t, id)
	require.EqualValues(t, 1, originHits.Load(), "the origin's token was kept and reused")
}

// A 401 that comes after a redirect on the same endpoint is the endpoint
// rejecting the token, so the client re-runs the handshake and succeeds.
func TestAuthenticatedDoSameEndpointRedirect401Rehandshakes(t *testing.T) {
	auth := &ServerPeerIDAuth{PrivKey: mustKey(t), TokenTTL: 50 * time.Millisecond, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next:            func(_ peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "authed") }}
	mux := http.NewServeMux()
	mux.HandleFunc("/r", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/auth", http.StatusFound) })
	mux.Handle("/", auth)
	s := httptest.NewServer(mux)
	defer s.Close()

	client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	get := func() (string, int) {
		req, err := http.NewRequest("GET", s.URL+"/r", nil)
		require.NoError(t, err)
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		_, resp, err := client.AuthenticatedDo(s.Client(), req)
		require.NoError(t, err)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(b), resp.StatusCode
	}
	b, st := get()
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, "authed", b)
	time.Sleep(120 * time.Millisecond) // the server expires the token
	b, st = get()
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, "authed", b)
}

// A redirect to another endpoint before the server is authenticated stops the
// handshake, and the other endpoint's response body is closed.
func TestAuthenticatedDoRedirectBeforeServerAuthenticatedStops(t *testing.T) {
	other := httptest.NewServer(&ServerPeerIDAuth{PrivKey: mustKey(t), TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true }})
	defer other.Close()
	origin := httptest.NewServer(http.RedirectHandler(other.URL+"/", http.StatusFound))
	defer origin.Close()

	var closed atomic.Int32
	hc := &http.Client{Transport: closeCountingRoundTripper{RoundTripper: http.DefaultTransport, closed: &closed}}
	client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	req, err := http.NewRequest("GET", origin.URL+"/", nil)
	require.NoError(t, err)
	_, resp, err := client.AuthenticatedDo(hc, req)
	require.ErrorContains(t, err, "redirected to another endpoint before the server was authenticated")
	require.Nil(t, resp)
	// http.Client closes the redirect's body, the client the other endpoint's 401.
	require.EqualValues(t, 2, closed.Load())
}

// A bearer in the response of another endpoint, reached by a redirect after the
// handshake, is not cached as the origin's token.
func TestAuthenticatedDoIgnoresTokenFromRedirectTarget(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Authentication-Info", `libp2p-PeerID bearer="planted"`)
	}))
	defer other.Close()
	var redirect atomic.Bool
	originKey := mustKey(t)
	originID, err := peer.IDFromPrivateKey(originKey)
	require.NoError(t, err)
	origin := httptest.NewServer(&ServerPeerIDAuth{PrivKey: originKey, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true },
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			if redirect.Load() {
				http.Redirect(w, r, other.URL, http.StatusFound)
			}
		}})
	defer origin.Close()

	client := &ClientPeerIDAuth{PrivKey: mustKey(t)}
	get := func() (peer.ID, int) {
		req, err := http.NewRequest("GET", origin.URL, nil)
		require.NoError(t, err)
		id, resp, err := client.AuthenticatedDo(origin.Client(), req)
		require.NoError(t, err)
		resp.Body.Close()
		return id, resp.StatusCode
	}
	redirect.Store(true)
	id, st := get()
	require.Equal(t, http.StatusOK, st)
	require.Empty(t, id)
	require.False(t, client.HasToken(origin.Listener.Addr().String()))

	redirect.Store(false)
	id, st = get()
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, originID, id)
}
