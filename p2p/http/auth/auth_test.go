package httppeeridauth

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/sec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMutualAuth tests that we can do a mutually authenticated round trip
func TestMutualAuth(t *testing.T) {
	originalLogger := log
	defer func() {
		log = originalLogger
	}()
	// Override to print debug logs
	log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))

	zeroBytes := make([]byte, 64)
	serverKey, _, err := crypto.GenerateEd25519Key(bytes.NewReader(zeroBytes))
	require.NoError(t, err)

	type clientTestCase struct {
		name         string
		clientKeyGen func(t *testing.T) crypto.PrivKey
	}

	clientTestCases := []clientTestCase{
		{
			name: "ED25519",
			clientKeyGen: func(t *testing.T) crypto.PrivKey {
				t.Helper()
				clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
				require.NoError(t, err)
				return clientKey
			},
		},
		{
			name: "RSA",
			clientKeyGen: func(t *testing.T) crypto.PrivKey {
				t.Helper()
				clientKey, _, err := crypto.GenerateRSAKeyPair(2048, rand.Reader)
				require.NoError(t, err)
				return clientKey
			},
		},
	}

	type serverTestCase struct {
		name      string
		serverGen func(t *testing.T) (*httptest.Server, *ServerPeerIDAuth)
	}

	serverTestCases := []serverTestCase{
		{
			name: "no TLS",
			serverGen: func(t *testing.T) (*httptest.Server, *ServerPeerIDAuth) {
				t.Helper()
				auth := ServerPeerIDAuth{
					PrivKey: serverKey,
					ValidHostnameFn: func(s string) bool {
						return s == "example.com"
					},
					TokenTTL: time.Hour,
					NoTLS:    true,
				}

				ts := httptest.NewServer(&auth)
				t.Cleanup(ts.Close)
				return ts, &auth
			},
		},
		{
			name: "TLS",
			serverGen: func(t *testing.T) (*httptest.Server, *ServerPeerIDAuth) {
				t.Helper()
				auth := ServerPeerIDAuth{
					PrivKey: serverKey,
					ValidHostnameFn: func(s string) bool {
						return s == "example.com"
					},
					TokenTTL: time.Hour,
				}

				ts := httptest.NewTLSServer(&auth)
				t.Cleanup(ts.Close)
				return ts, &auth
			},
		},
	}

	for _, ctc := range clientTestCases {
		for _, stc := range serverTestCases {
			t.Run(ctc.name+"+"+stc.name, func(t *testing.T) {
				ts, server := stc.serverGen(t)
				client := ts.Client()
				roundTripper := instrumentedRoundTripper{RoundTripper: client.Transport}
				client.Transport = &roundTripper
				requestsSent := func() int {
					defer func() {
						roundTripper.timesRoundtripped = 0
						roundTripper.sentAuth = nil
					}()
					return roundTripper.timesRoundtripped
				}

				tlsClientConfig := roundTripper.TLSClientConfig()
				if tlsClientConfig != nil {
					// If we're using TLS, we need to set the SNI so that the
					// server can verify the request Host matches it.
					tlsClientConfig.ServerName = "example.com"
				}
				clientKey := ctc.clientKeyGen(t)
				clientAuth := ClientPeerIDAuth{PrivKey: clientKey}

				expectedServerID, err := peer.IDFromPrivateKey(serverKey)
				require.NoError(t, err)

				req, err := http.NewRequest("POST", ts.URL, nil)
				require.NoError(t, err)
				req.Host = "example.com"
				serverID, resp, err := clientAuth.AuthenticatedDo(client, req)
				require.NoError(t, err)
				require.Equal(t, expectedServerID, serverID)
				require.True(t, clientAuth.HasToken("example.com"))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Equal(t, 2, requestsSent())

				// Once more with the auth token
				req, err = http.NewRequest("POST", ts.URL, nil)
				require.NoError(t, err)
				req.Host = "example.com"
				serverID, resp, err = clientAuth.AuthenticatedDo(client, req)
				require.NoError(t, err)
				require.Contains(t, roundTripper.lastSentAuth(), "bearer=")
				require.Equal(t, expectedServerID, serverID)
				require.True(t, clientAuth.HasToken("example.com"))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Equal(t, 1, requestsSent(), "should only call newRequest once since we have a token")

				t.Run("Tokens Expired", func(t *testing.T) {
					// Clear the auth token on the server side
					server.TokenTTL = 1 // Small TTL
					time.Sleep(100 * time.Millisecond)
					resetServerTokenTTL := sync.OnceFunc(func() {
						server.TokenTTL = time.Hour
					})

					req, err := http.NewRequest("POST", ts.URL, nil)
					require.NoError(t, err)
					req.Host = "example.com"
					req.GetBody = func() (io.ReadCloser, error) {
						resetServerTokenTTL()
						return nil, nil
					}
					serverID, resp, err = clientAuth.AuthenticatedDo(client, req)
					require.NoError(t, err)
					require.Contains(t, roundTripper.lastSentAuth(), "bearer=")
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Equal(t, expectedServerID, serverID)
					require.True(t, clientAuth.HasToken("example.com"))
					require.Equal(t, 3, requestsSent(), "should call newRequest 3x since our token expired")
				})

				t.Run("Tokens Invalidated", func(t *testing.T) {
					// Clear the auth token on the server side
					key := make([]byte, 32)
					_, err := rand.Read(key)
					if err != nil {
						panic(err)
					}
					server.hmacPool = newHmacPool(key)

					req, err := http.NewRequest("POST", ts.URL, nil)
					req.GetBody = func() (io.ReadCloser, error) {
						return nil, nil
					}
					require.NoError(t, err)
					req.Host = "example.com"
					serverID, resp, err = clientAuth.AuthenticatedDo(client, req)
					require.NoError(t, err)
					require.Contains(t, roundTripper.lastSentAuth(), "bearer=")
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Equal(t, expectedServerID, serverID)
					require.True(t, clientAuth.HasToken("example.com"))
					require.Equal(t, 3, requestsSent(), "should call have sent 3 reqs since our token expired")
				})

			})
		}
	}
}

// TestAuthenticateServerWithRoundTripper checks that a pinned request sends the
// body and the cached token only to the expected server.
func TestAuthenticateServerWithRoundTripper(t *testing.T) {
	ed25519Key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	rsaKey, _, err := crypto.GenerateRSAKeyPair(2048, rand.Reader)
	require.NoError(t, err)
	_, otherPub, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	otherID, err := peer.IDFromPublicKey(otherPub)
	require.NoError(t, err)

	const reqBody = "for the expected server only"

	for _, serverKey := range []crypto.PrivKey{ed25519Key, rsaKey} {
		for _, useTLS := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/TLS=%t", serverKey.Type(), useTLS), func(t *testing.T) {
				serverID, err := peer.IDFromPrivateKey(serverKey)
				require.NoError(t, err)

				var (
					mu         sync.Mutex
					gotAuths   []string // Authorization header of each request the server got
					gotBodies  []string // body of each request the server got
					gotHandled []string // body of each request that reached Next
				)
				auth := &ServerPeerIDAuth{
					PrivKey:         serverKey,
					ValidHostnameFn: func(s string) bool { return s == "example.com" },
					TokenTTL:        time.Hour,
					NoTLS:           !useTLS,
					Next: func(_ peer.ID, _ http.ResponseWriter, r *http.Request) {
						b, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						mu.Lock()
						gotHandled = append(gotHandled, string(b))
						mu.Unlock()
					},
				}
				recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					mu.Lock()
					gotAuths = append(gotAuths, r.Header.Get("Authorization"))
					gotBodies = append(gotBodies, string(b))
					mu.Unlock()
					r.Body = io.NopCloser(bytes.NewReader(b))
					auth.ServeHTTP(w, r)
				})
				var ts *httptest.Server
				if useTLS {
					ts = httptest.NewTLSServer(recorder)
				} else {
					ts = httptest.NewServer(recorder)
				}
				t.Cleanup(ts.Close)
				client := ts.Client()
				if useTLS {
					client.Transport.(*http.Transport).TLSClientConfig.ServerName = "example.com"
				}
				newRequest := func() *http.Request {
					req, err := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(reqBody))
					require.NoError(t, err)
					req.Host = "example.com"
					return req
				}
				// received returns what the server got since the last call.
				received := func() (auths, bodies, handled []string) {
					mu.Lock()
					defer mu.Unlock()
					auths, bodies, handled = gotAuths, gotBodies, gotHandled
					gotAuths, gotBodies, gotHandled = nil, nil, nil
					return auths, bodies, handled
				}

				clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
				require.NoError(t, err)
				clientAuth := ClientPeerIDAuth{PrivKey: clientKey, TokenTTL: time.Hour}

				// The wrong server only gets the first handshake request, without the body.
				req := newRequest()
				body := &closeTrackingBody{Reader: req.Body}
				req.Body = body
				_, resp, err := clientAuth.AuthenticateServerWithRoundTripper(client.Transport, req, otherID)
				var mismatch sec.ErrPeerIDMismatch
				require.ErrorAs(t, err, &mismatch)
				require.Equal(t, sec.ErrPeerIDMismatch{Expected: otherID, Actual: serverID}, mismatch)
				require.Nil(t, resp)
				require.True(t, body.closed.Load(), "the unsent body should be closed")
				_, bodies, handled := received()
				require.Equal(t, []string{""}, bodies)
				require.Empty(t, handled)
				require.False(t, clientAuth.HasToken("example.com"))

				// The expected server gets the body once, after it authenticates.
				id, resp, err := clientAuth.AuthenticateServerWithRoundTripper(client.Transport, newRequest(), serverID)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, serverID, id)
				_, bodies, handled = received()
				require.Equal(t, []string{"", reqBody}, bodies)
				require.Equal(t, []string{reqBody}, handled)
				require.True(t, clientAuth.HasToken("example.com"))

				// With a token cached, a pinned request still runs the handshake
				// and doesn't send the token.
				key, _ := tokenKeyFor(client.Transport, newRequest())
				token := clientAuth.tm.tokenMap[key].token
				require.NotEmpty(t, token)
				id, resp, err = clientAuth.AuthenticateServerWithRoundTripper(client.Transport, newRequest(), serverID)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, serverID, id)
				auths, bodies, handled := received()
				require.NotContains(t, auths, token)
				require.Equal(t, []string{"", reqBody}, bodies)
				require.Equal(t, []string{reqBody}, handled)

				// Unpinned requests still use the cached token.
				_, resp, err = clientAuth.AuthenticatedDo(client, newRequest())
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				auths, _, handled = received()
				require.Equal(t, []string{clientAuth.tm.tokenMap[key].token}, auths)
				require.Equal(t, []string{reqBody}, handled)
			})
		}
	}
}

func TestBodyNotSentDuringRedirect(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Empty(t, string(b))
		if r.URL.Path != "/redirected" {
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
	}))
	t.Cleanup(ts.Close)
	client := ts.Client()
	clientKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientAuth := ClientPeerIDAuth{PrivKey: clientKey}

	req, err :=
		http.NewRequest(
			"POST",
			ts.URL,
			strings.NewReader("Only for authenticated servers"),
		)
	req.Host = "example.com"
	require.NoError(t, err)
	_, _, err = clientAuth.AuthenticatedDo(client, req)
	require.ErrorContains(t, err, "signature not set") // server doesn't actually handshake
}

type closeTrackingBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *closeTrackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

type instrumentedRoundTripper struct {
	http.RoundTripper
	timesRoundtripped int
	// sentAuth is the Authorization header of each request sent.
	sentAuth []string
}

func (irt *instrumentedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	irt.timesRoundtripped++
	irt.sentAuth = append(irt.sentAuth, req.Header.Get("Authorization"))
	return irt.RoundTripper.RoundTrip(req)
}

// lastSentAuth returns the Authorization header of the most recent request
// sent, or "" if none was sent.
func (irt *instrumentedRoundTripper) lastSentAuth() string {
	if len(irt.sentAuth) == 0 {
		return ""
	}
	return irt.sentAuth[len(irt.sentAuth)-1]
}

func (irt *instrumentedRoundTripper) TLSClientConfig() *tls.Config {
	return irt.RoundTripper.(*http.Transport).TLSClientConfig
}

func TestAuthenticatedDo_ClosesHandshakeResponse(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	auth := ServerPeerIDAuth{
		PrivKey: serverKey,
		ValidHostnameFn: func(s string) bool {
			return s == "example.com"
		},
		TokenTTL: time.Hour,
		NoTLS:    true,
	}
	ts := httptest.NewServer(&auth)
	t.Cleanup(ts.Close)

	client := ts.Client()
	var closed atomic.Int32
	client.Transport = closeCountingRoundTripper{
		RoundTripper: client.Transport,
		closed:       &closed,
	}

	req, err := http.NewRequest("POST", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "example.com"

	clientAuth := ClientPeerIDAuth{PrivKey: clientKey}
	_, resp, err := clientAuth.AuthenticatedDo(client, req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.EqualValues(t, 1, closed.Load(), "handshake-only response body must be closed before returning")

	require.NoError(t, resp.Body.Close())
	require.EqualValues(t, 2, closed.Load(), "final response body remains owned by the caller")
}

func TestAuthenticatedDo_ClosesRejectedTokenResponse(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	auth := ServerPeerIDAuth{
		PrivKey: serverKey,
		ValidHostnameFn: func(s string) bool {
			return s == "example.com"
		},
		TokenTTL: time.Hour,
		NoTLS:    true,
	}
	ts := httptest.NewServer(&auth)
	t.Cleanup(ts.Close)

	client := ts.Client()
	var closed atomic.Int32
	client.Transport = closeCountingRoundTripper{
		RoundTripper: client.Transport,
		closed:       &closed,
	}

	clientAuth := ClientPeerIDAuth{PrivKey: clientKey}
	req, err := http.NewRequest("POST", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "example.com"
	_, resp, err := clientAuth.AuthenticatedDo(client, req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.True(t, clientAuth.HasToken("example.com"))

	closed.Store(0)
	// Simulate server-side token invalidation so the client has to reauthenticate.
	auth.hmacPool = newHmacPool([]byte("server-side-token-key-rotated-32"))

	req, err = http.NewRequest("POST", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "example.com"
	req.GetBody = func() (io.ReadCloser, error) {
		return nil, nil
	}

	_, resp, err = clientAuth.AuthenticatedDo(client, req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.EqualValues(t, 2, closed.Load(), "rejected token and handshake challenge bodies must be closed before returning")

	require.NoError(t, resp.Body.Close())
	require.EqualValues(t, 3, closed.Load(), "final reauthenticated response body remains owned by the caller")
}

type closeCountingRoundTripper struct {
	http.RoundTripper
	closed *atomic.Int32
}

func (rt closeCountingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.RoundTripper.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body = closeCountingBody{ReadCloser: resp.Body, closed: rt.closed}
	}
	return resp, err
}

type closeCountingBody struct {
	io.ReadCloser
	closed *atomic.Int32
}

func (b closeCountingBody) Close() error {
	b.closed.Add(1)
	return b.ReadCloser.Close()
}

func TestConcurrentAuth(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	auth := ServerPeerIDAuth{
		PrivKey: serverKey,
		ValidHostnameFn: func(s string) bool {
			return s == "example.com"
		},
		TokenTTL: time.Hour,
		NoTLS:    true,
		Next: func(_ peer.ID, w http.ResponseWriter, r *http.Request) {
			reqBody, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			_, err = w.Write(reqBody)
			require.NoError(t, err)
		},
	}

	ts := httptest.NewServer(&auth)
	t.Cleanup(ts.Close)

	wg := sync.WaitGroup{}
	for i := range 10 {
		wg.Go(func() {
			clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
			require.NoError(t, err)

			clientAuth := ClientPeerIDAuth{PrivKey: clientKey}
			reqBody := fmt.Appendf(nil, "echo %d", i)
			req, err := http.NewRequest("POST", ts.URL, bytes.NewReader(reqBody))
			require.NoError(t, err)
			req.Host = "example.com"

			client := ts.Client()
			_, resp, err := clientAuth.AuthenticatedDo(client, req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			respBody, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, reqBody, respBody)
		})
	}
	wg.Wait()
}

// TestServerPeerIDAuth_OversizedClientPublicKey rejects a client-initiated
// handshake whose public key would overflow the opaque scratch buffer, without panicking.
func TestServerPeerIDAuth_OversizedClientPublicKey(t *testing.T) {
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	auth := ServerPeerIDAuth{
		PrivKey: serverKey,
		ValidHostnameFn: func(s string) bool {
			return s == "example.com"
		},
		TokenTTL: time.Hour,
		NoTLS:    true,
	}
	ts := httptest.NewServer(&auth)
	t.Cleanup(ts.Close)

	largeKey := bytes.Repeat([]byte{0xAB}, 900)
	challenge := bytes.Repeat([]byte{0x11}, 32)
	authHeader := fmt.Sprintf(
		`libp2p-PeerID challenge-server="%s", public-key="%s"`,
		base64.URLEncoding.EncodeToString(challenge),
		base64.URLEncoding.EncodeToString(largeKey),
	)

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "example.com"
	req.Header.Set("Authorization", authHeader)

	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}
