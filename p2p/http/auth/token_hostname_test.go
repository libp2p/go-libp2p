package httppeeridauth

import (
	"context"
	"crypto/rand"
	"io"
	"net"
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
