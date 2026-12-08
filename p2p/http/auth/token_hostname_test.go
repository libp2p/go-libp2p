package httppeeridauth

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

// Token minted for tenant-a must not authenticate on tenant-b.
func TestBearerTokenBoundToHostname(t *testing.T) {
	serverKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	auth := ServerPeerIDAuth{
		PrivKey:         serverKey,
		ValidHostnameFn: func(s string) bool { return s == "tenant-a.example" || s == "tenant-b.example" },
		TokenTTL:        time.Hour,
		NoTLS:           true,
		Next:            func(peer.ID, http.ResponseWriter, *http.Request) {},
	}
	ts := httptest.NewServer(&auth)
	defer ts.Close()

	client := ClientPeerIDAuth{PrivKey: clientKey}
	req, _ := http.NewRequest("GET", ts.URL, nil)
	req.Host = "tenant-a.example"
	_, resp, err := client.AuthenticatedDo(ts.Client(), req)
	require.NoError(t, err)
	resp.Body.Close()
	target := req.URL.Host
	ti, ok := client.tm.get(tokenKey{hostname: "tenant-a.example", scheme: "http", target: target}, time.Hour)
	require.True(t, ok)

	replay, _ := http.NewRequest("GET", ts.URL, nil)
	replay.Host = "tenant-b.example"
	replay.Header.Set("Authorization", ti.token)
	resp, err = ts.Client().Do(replay)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "token for tenant-a accepted on tenant-b")
	require.NotEmpty(t, resp.Header.Get("WWW-Authenticate"), "rejection should carry a fresh challenge")

	// A client holding the wrong host's token falls back to a fresh handshake.
	client.tm.set(tokenKey{hostname: "tenant-b.example", scheme: "http", target: target}, ti)
	req, _ = http.NewRequest("GET", ts.URL, nil)
	req.Host = "tenant-b.example"
	req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	_, resp, err = client.AuthenticatedDo(ts.Client(), req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// A token obtained over https must not be sent on a plain http request to the same host.
// The token comes from a real handshake, so this fails if the scheme is dropped from the key.
func TestTokenNotReusedAcrossSchemes(t *testing.T) {
	serverKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	ts := httptest.NewTLSServer(&ServerPeerIDAuth{
		PrivKey:  serverKey,
		TokenTTL: time.Hour,
		Next:     func(peer.ID, http.ResponseWriter, *http.Request) {},
	})
	defer ts.Close()
	tr := ts.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, ts.Listener.Addr().String())
	}

	client := ClientPeerIDAuth{PrivKey: clientKey, TokenTTL: time.Hour}
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	_, resp, err := client.AuthenticatedDo(&http.Client{Transport: tr}, req)
	require.NoError(t, err)
	resp.Body.Close()
	require.True(t, client.HasToken("example.com"))

	var sent []string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})
	req, _ = http.NewRequest("GET", "http://example.com/", nil)
	_, resp, _ = client.AuthenticateWithRoundTripper(rt, req)
	if resp != nil {
		resp.Body.Close()
	}
	require.NotEmpty(t, sent)
	for _, a := range sent {
		require.NotContains(t, a, "bearer=", "https token sent over http")
	}
}

func TestTokenMapPerHostEndpoints(t *testing.T) {
	var tm tokenMap
	now := time.Now()
	a1 := tokenKey{hostname: "a.example", scheme: "https", target: "a.example"}
	a2 := tokenKey{hostname: "a.example", scheme: "http", target: "192.0.2.1:80"}
	b1 := tokenKey{hostname: "b.example", scheme: "https", target: "b.example"}
	tm.set(a1, tokenInfo{token: "a1", insertedAt: now})
	tm.set(a2, tokenInfo{token: "a2", insertedAt: now.Add(-2 * time.Hour)})
	tm.set(b1, tokenInfo{token: "b1", insertedAt: now.Add(-2 * time.Hour)})

	ti, ok := tm.get(a1, time.Hour)
	require.True(t, ok)
	require.Equal(t, "a1", ti.token)

	// An expired endpoint is dropped without affecting the host's other endpoints.
	_, ok = tm.get(a2, time.Hour)
	require.False(t, ok)
	require.True(t, tm.hasHostname("a.example", time.Hour))
	_, ok = tm.get(a1, time.Hour)
	require.True(t, ok)

	// hasHostname honors the TTL, and a TTL of 0 never expires.
	require.False(t, tm.hasHostname("b.example", time.Hour))
	require.True(t, tm.hasHostname("b.example", 0))

	// Once a host's last token expires, nothing is kept for it.
	_, ok = tm.get(b1, time.Hour)
	require.False(t, ok)
	require.NotContains(t, tm.tokenMap, b1)
	require.NotContains(t, tm.newest, "b.example")
	require.False(t, tm.hasHostname("b.example", 0))

	// A refreshed token makes the host usable again.
	tm.set(b1, tokenInfo{token: "b1", insertedAt: now.Add(-2 * time.Hour)})
	tm.set(b1, tokenInfo{token: "b1-new", insertedAt: now})
	require.True(t, tm.hasHostname("b.example", time.Hour))

	// A rejected token is dropped without affecting the other hosts.
	tm.delete(a1)
	require.False(t, tm.hasHostname("a.example", time.Hour))
	require.True(t, tm.hasHostname("b.example", time.Hour))
}

func TestTokenKeyFor(t *testing.T) {
	withName := &http.Transport{TLSClientConfig: &tls.Config{ServerName: "name.example"}}
	abs, _ := http.NewRequest("GET", "https://192.0.2.1:443/", nil)
	abs.Host = "h.example"
	rel, _ := http.NewRequest("GET", "/", nil)
	rel.Host = "h.example"

	for _, tc := range []struct {
		name string
		rt   http.RoundTripper
		req  *http.Request
		key  tokenKey
		ok   bool
	}{
		{"from URL", http.DefaultTransport, abs, tokenKey{"h.example", "https", "192.0.2.1:443", "192.0.2.1"}, true},
		// The transport's TLS config is never read (net/http sets it on first use).
		{"transport TLS config not read", withName, abs, tokenKey{"h.example", "https", "192.0.2.1:443", "192.0.2.1"}, true},
		{"client transport TLS config not read", clientAsRoundTripper{&http.Client{Transport: withName}}, abs, tokenKey{"h.example", "https", "192.0.2.1:443", "192.0.2.1"}, true},
		{"client default transport", clientAsRoundTripper{&http.Client{}}, abs, tokenKey{"h.example", "https", "192.0.2.1:443", "192.0.2.1"}, true},
		{"relative URL", http.DefaultTransport, rel, tokenKey{"h.example", "", "", ""}, false},
		{"round tripper endpoint", endpointRT{"https", "192.0.2.2:443", "other.example"}, rel, tokenKey{"h.example", "https", "192.0.2.2:443", "other.example"}, true},
		{"round tripper endpoint unknown", endpointRT{}, abs, tokenKey{hostname: "h.example"}, false},
		{"client round tripper endpoint", clientAsRoundTripper{&http.Client{Transport: endpointRT{"https", "192.0.2.2:443", "other.example"}}}, rel, tokenKey{"h.example", "https", "192.0.2.2:443", "other.example"}, true},
	} {
		key, ok := tokenKeyFor(tc.rt, tc.req)
		require.Equal(t, tc.key, key, tc.name)
		require.Equal(t, tc.ok, ok, tc.name)
	}
}

// A round tripper that picks the endpoint without reporting it could send the
// token anywhere, so the token is not kept.
func TestTokenNotKeptForUnknownEndpoint(t *testing.T) {
	serverKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	ts := httptest.NewServer(&ServerPeerIDAuth{
		PrivKey:         serverKey,
		TokenTTL:        time.Hour,
		NoTLS:           true,
		ValidHostnameFn: func(string) bool { return true },
		Next:            func(peer.ID, http.ResponseWriter, *http.Request) {},
	})
	defer ts.Close()
	var sent []string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.Header.Get("Authorization"))
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", ts.Listener.Addr().String()
		return http.DefaultTransport.RoundTrip(r)
	})

	client := ClientPeerIDAuth{PrivKey: clientKey, TokenTTL: time.Hour}
	for range 2 {
		req, _ := http.NewRequest("GET", "/", nil)
		req.Host = "h.example"
		_, resp, err := client.AuthenticateWithRoundTripper(rt, req)
		require.NoError(t, err)
		resp.Body.Close()
	}
	require.False(t, client.HasToken("h.example"))
	for _, a := range sent {
		require.NotContains(t, a, "bearer=")
	}
}

func TestHasTokenHonorsTTL(t *testing.T) {
	client := ClientPeerIDAuth{TokenTTL: time.Hour}
	client.tm.set(tokenKey{hostname: "h.example", scheme: "https", target: "h.example"},
		tokenInfo{token: "t", insertedAt: time.Now().Add(-2 * time.Hour)})
	require.False(t, client.HasToken("h.example"))
	client.TokenTTL = 0
	require.True(t, client.HasToken("h.example"))
}

// Many goroutines share one client and one fresh transport, which net/http sets
// up on first use. Meant to run with -race.
func TestClientConcurrentUse(t *testing.T) {
	serverKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	ts := httptest.NewServer(&ServerPeerIDAuth{
		PrivKey:         serverKey,
		TokenTTL:        time.Hour,
		NoTLS:           true,
		ValidHostnameFn: func(string) bool { return true },
		Next:            func(peer.ID, http.ResponseWriter, *http.Request) {},
	})
	defer ts.Close()

	client := &ClientPeerIDAuth{PrivKey: clientKey, TokenTTL: time.Hour}
	httpClient := &http.Client{Transport: &http.Transport{}}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 10 {
				host := fmt.Sprintf("h%d.example", (i+j)%4)
				req, _ := http.NewRequest("GET", ts.URL, nil)
				req.Host = host
				req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
				_, resp, err := client.AuthenticatedDo(httpClient, req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				client.HasToken(host)
			}
		}()
	}
	wg.Wait()
	for i := range 4 {
		require.True(t, client.HasToken(fmt.Sprintf("h%d.example", i)))
	}
}

type endpointRT struct{ scheme, target, tlsServerName string }

func (e endpointRT) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

func (e endpointRT) PeerIDAuthEndpoint() (string, string, string) {
	return e.scheme, e.target, e.tlsServerName
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHasTokenForRequestHonorsEndpointAndTTL(t *testing.T) {
	client := &ClientPeerIDAuth{TokenTTL: time.Hour}
	req, _ := http.NewRequest("GET", "https://h.example/x", nil)
	req.Host = "h.example" // Host.RoundTrip fills this in from the URL before the check

	// No token yet: nothing to reuse.
	require.False(t, client.HasTokenForRequest(http.DefaultTransport, req))

	// A token for this endpoint that expired two hours ago is not reused.
	key := tokenKey{hostname: "h.example", scheme: "https", target: "h.example:443", tlsServerName: "h.example"}
	client.tm.set(key, tokenInfo{token: "t", insertedAt: time.Now().Add(-2 * time.Hour)})
	require.False(t, client.HasTokenForRequest(http.DefaultTransport, req), "expired token")

	// A fresh token for this endpoint is reused.
	client.tm.set(key, tokenInfo{token: "t", insertedAt: time.Now()})
	require.True(t, client.HasTokenForRequest(http.DefaultTransport, req))

	// A token for a different endpoint (same host, plain http) is not reused.
	httpReq, _ := http.NewRequest("GET", "http://h.example/x", nil)
	httpReq.Host = "h.example"
	require.False(t, client.HasTokenForRequest(http.DefaultTransport, httpReq), "different scheme")
}

// A hand-built request without a URL fails with net/http's error instead of
// panicking.
func TestAuthenticatedDoRequestWithoutURL(t *testing.T) {
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	client := ClientPeerIDAuth{PrivKey: key}
	_, _, err = client.AuthenticatedDo(http.DefaultClient, &http.Request{Method: "GET", Host: "h.example", Header: http.Header{}})
	require.ErrorContains(t, err, "nil Request.URL")
}
