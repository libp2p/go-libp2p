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

// A cached token the server has expired must be evicted when it is rejected, even
// when the request can't be retried in place (GetBody is nil). Otherwise every later
// request to that endpoint replays the token the server already refused and fails
// the same way, locking the endpoint out for the life of the client.
func TestRejectedTokenEvictedWhenRequestCannotBeRetried(t *testing.T) {
	serverKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	auth := ServerPeerIDAuth{
		PrivKey:         serverKey,
		ValidHostnameFn: func(s string) bool { return s == "h.example" },
		TokenTTL:        50 * time.Millisecond, // the server expires the bearer quickly
		NoTLS:           true,
		Next:            func(peer.ID, http.ResponseWriter, *http.Request) {},
	}
	ts := httptest.NewServer(&auth)
	defer ts.Close()

	// Client TokenTTL 0: the client never expires the token on its own, so it keeps
	// sending one the server has already expired. This is the default zero value.
	client := ClientPeerIDAuth{PrivKey: clientKey}

	var target string
	do := func() (int, error) {
		req, _ := http.NewRequest("GET", ts.URL, nil) // a GET with no body: GetBody is nil
		req.Host = "h.example"
		require.Nil(t, req.GetBody)
		_, resp, err := client.AuthenticatedDo(ts.Client(), req)
		target = req.URL.Host
		st := 0
		if resp != nil {
			st = resp.StatusCode
			io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
			resp.Body.Close()
		}
		return st, err
	}
	key := func() tokenKey { return tokenKey{hostname: "h.example", scheme: "http", target: target} }

	// 1) First request: full handshake, caches a bearer.
	st, err := do()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, st)
	_, ok := client.tm.get(key(), 0)
	require.True(t, ok, "a token should be cached after the handshake")

	// 2) Let the server expire the bearer. The client TTL is 0, so the client still
	// believes the token is valid and sends it.
	time.Sleep(120 * time.Millisecond)

	// 3) The server rejects the token. This request has no body to resend, so it
	// cannot re-run the handshake and returns an error -- but the rejected token
	// must now be gone from the cache.
	_, err = do()
	require.Error(t, err, "a 401 on a request without GetBody cannot be retried in place")
	_, ok = client.tm.get(key(), 0)
	require.False(t, ok, "the rejected token must be evicted, not kept to be replayed")

	// 4) The next request is a cache miss, so it runs a fresh handshake and succeeds,
	// instead of replaying the rejected token and failing forever.
	st, err = do()
	require.NoError(t, err, "the next request should recover with a fresh handshake")
	require.Equal(t, http.StatusOK, st)
}
