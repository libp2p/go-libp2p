package libp2phttp_test

import (
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
