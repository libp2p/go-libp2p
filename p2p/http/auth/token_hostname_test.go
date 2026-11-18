package httppeeridauth

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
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
func TestTokenNotReusedAcrossSchemes(t *testing.T) {
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	client := ClientPeerIDAuth{PrivKey: clientKey, TokenTTL: time.Hour}
	client.tm.set(tokenKey{hostname: "example.com", scheme: "https", target: "example.com"}, tokenInfo{token: "secret", insertedAt: time.Now()})

	var seen string
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
	}))
	defer ts.Close()
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Host = ts.Listener.Addr().String()
		return http.DefaultTransport.RoundTrip(r)
	})
	req, _ := http.NewRequest("GET", "http://example.com/", nil)
	_, resp, _ := client.AuthenticateWithRoundTripper(rt, req)
	if resp != nil {
		resp.Body.Close()
	}
	require.NotContains(t, seen, "secret", "https token sent over http")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
