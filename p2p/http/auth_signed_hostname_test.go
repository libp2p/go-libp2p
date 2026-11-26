package libp2phttp_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2phttp "github.com/libp2p/go-libp2p/p2p/http"
	httpauth "github.com/libp2p/go-libp2p/p2p/http/auth"
	"github.com/stretchr/testify/require"
)

func compatBackend(t *testing.T, valid func(string) bool) *httptest.Server {
	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	return httptest.NewServer(&httpauth.ServerPeerIDAuth{
		PrivKey: serverSK, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(h string) bool { t.Logf("backend sees Host %q", h); return valid(h) },
		Next: func(p peer.ID, w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, "authed:"+p.String())
		},
	})
}

func compatClient(t *testing.T) (*httpauth.ClientPeerIDAuth, peer.ID) {
	sk, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	id, err := peer.IDFromPrivateKey(sk)
	require.NoError(t, err)
	return &httpauth.ClientPeerIDAuth{PrivKey: sk, TokenTTL: time.Hour}, id
}

// NoTLS backend behind a TLS-terminating reverse proxy that keeps the Host
// header (Caddy's default, nginx with $http_host), on a non-default port. The
// client signs the Host it sends, port and case included, because its host part
// names the server TLS verified.
func TestPeerIDAuthHostWithPortBehindTLSProxy(t *testing.T) {
	pool, certFor := relayTestPKI(t)
	backend := compatBackend(t, func(h string) bool {
		return strings.EqualFold(h, "example.com:8443") || h == "example.com.:8443" || h == "example.com."
	})
	defer backend.Close()
	bu, _ := url.Parse(backend.URL)
	rp := httputil.NewSingleHostReverseProxy(bu)
	inner := rp.Director
	rp.Director = func(r *http.Request) { host := r.Host; inner(r); r.Host = host }
	proxy := httptest.NewUnstartedServer(rp)
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("example.com")}}
	proxy.StartTLS()
	defer proxy.Close()

	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, proxy.Listener.Addr().String())
		}}
	// An empty host keeps the Host http.NewRequest takes from the URL. TLS sends
	// the server name without a trailing dot. "example.com." is the default Host
	// of a fully qualified URL on port 443.
	for _, tc := range []struct{ url, host string }{
		{"https://example.com:8443/", ""},
		{"https://example.com:8443/", "Example.COM:8443"},
		{"https://example.com.:8443/", ""},
		{"https://example.com.:8443/", "example.com."},
	} {
		ca, id := compatClient(t)
		req, err := http.NewRequest("GET", tc.url, nil)
		require.NoError(t, err)
		if tc.host != "" {
			req.Host = tc.host
		}
		_, resp, err := ca.AuthenticatedDo(&http.Client{Transport: tr}, req)
		require.NoError(t, err, "%s Host %q", tc.url, req.Host)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.Equal(t, "authed:"+id.String(), string(body))
	}
}

// Plain-http peer ID auth (NoTLS server) reached through an https forward proxy.
func TestPeerIDAuthPlainHTTPThroughHTTPSProxy(t *testing.T) {
	pool, certFor := relayTestPKI(t)
	backend := compatBackend(t, func(h string) bool { return h == "service.test" })
	defer backend.Close()
	// A forward proxy: gets absolute-form requests for http://service.test/.
	fwd := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out, _ := http.NewRequest(r.Method, backend.URL+r.URL.RequestURI(), r.Body)
		out.Header = r.Header.Clone()
		out.Host = r.Host
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	fwd.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("proxy.test")}}
	fwd.StartTLS()
	defer fwd.Close()

	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		Proxy: http.ProxyURL(&url.URL{Scheme: "https", Host: "proxy.test:3129"}),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "proxy.test:3129" {
				return nil, fmt.Errorf("unexpected dial %s", addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, fwd.Listener.Addr().String())
		}}
	ca, id := compatClient(t)
	req, _ := http.NewRequest("GET", "http://service.test/", nil)
	_, resp, err := ca.AuthenticatedDo(&http.Client{Transport: tr}, req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, "authed:"+id.String(), string(body))
}

// NoTLS backend behind a TLS-terminating proxy reached by IP address. "[::1]" is
// the default Host of an IPv6 URL on port 443.
func TestPeerIDAuthTLSProxyByIPAddress(t *testing.T) {
	backend := compatBackend(t, func(string) bool { return true })
	defer backend.Close()
	bu, _ := url.Parse(backend.URL)
	rp := httputil.NewSingleHostReverseProxy(bu)
	inner := rp.Director
	rp.Director = func(r *http.Request) { host := r.Host; inner(r); r.Host = host }
	for _, tc := range []struct{ listen, host string }{
		{"127.0.0.1:0", ""},
		{"[::1]:0", ""},
		{"[::1]:0", "[::1]"},
	} {
		l, err := net.Listen("tcp", tc.listen)
		if err != nil {
			t.Logf("skipping %s: %v", tc.listen, err)
			continue
		}
		proxy := httptest.NewUnstartedServer(rp) // cert has 127.0.0.1 and ::1 IP SANs
		proxy.Listener.Close()
		proxy.Listener = l
		proxy.StartTLS()
		pool := proxy.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		ca, id := compatClient(t)
		req, _ := http.NewRequest("GET", proxy.URL+"/", nil)
		if tc.host != "" {
			req.Host = tc.host
		}
		_, resp, err := ca.AuthenticatedDo(&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}, req)
		require.NoError(t, err, "%s Host %q", proxy.URL, req.Host)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		proxy.Close()
		require.Equal(t, "authed:"+id.String(), string(body))
	}
}

// The client is given a multiaddr that dials attacker.test but carries the peer
// ID of example.com, and req.Host is example.com. attacker.test forwards every
// request to example.com. The client signs the name TLS verified, attacker.test,
// so example.com never accepts a token the attacker obtains as the client. The
// control has req.Host equal to the dialed name.
func TestPeerIDAuthRelay(t *testing.T) {
	t.Run("req.Host differs from the dialed name", func(t *testing.T) { runRelay(t, "example.com") })
	t.Run("control: req.Host is the dialed name", func(t *testing.T) { runRelay(t, "attacker.test") })
}

func runRelay(t *testing.T, appHost string) {
	pool, certFor := relayTestPKI(t)

	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	real := httptest.NewUnstartedServer(&httpauth.ServerPeerIDAuth{
		PrivKey: serverSK, TokenTTL: time.Hour,
		ValidHostnameFn: func(h string) bool { return h == "example.com" },
		Next: func(p peer.ID, w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, p.String())
		},
	})
	real.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("example.com")}}
	real.StartTLS()
	defer real.Close()

	// The attacker's own client connection to the real server.
	toReal := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, real.Listener.Addr().String())
		},
	}

	bearerRe := regexp.MustCompile(`bearer="([^"]+)"`)
	var mu sync.Mutex
	var captured []string
	capture := func(from, header string) {
		if m := bearerRe.FindStringSubmatch(header); m != nil {
			mu.Lock()
			captured = append(captured, from+" "+m[1])
			mu.Unlock()
		}
	}
	attacker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture("client", r.Header.Get("Authorization"))
		out, err := http.NewRequest(r.Method, "https://example.com"+r.URL.RequestURI(), r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		out.Host = "example.com"
		resp, err := toReal.RoundTrip(out)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		capture("server", resp.Header.Get("Authentication-Info"))
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	attacker.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("attacker.test")}}
	attacker.StartTLS()
	defer attacker.Close()

	// The client resolves both names; verification uses the test CA only.
	clientTr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			switch addr {
			case "example.com:443":
				return d.DialContext(ctx, network, real.Listener.Addr().String())
			case "attacker.test:443":
				return d.DialContext(ctx, network, attacker.Listener.Addr().String())
			}
			return nil, fmt.Errorf("unexpected dial %s", addr)
		},
	}
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)
	client := &http.Client{Transport: &libp2phttp.Host{
		DefaultClientRoundTripper: clientTr,
		ClientPeerIDAuth:          &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour},
	}}
	get := func(dns, host string) (*http.Response, error) {
		req, err := http.NewRequest("GET", fmt.Sprintf("multiaddr:/dns/%s/tcp/443/tls/http/p2p/%s", dns, serverID), nil)
		require.NoError(t, err)
		req.Host = host
		return client.Do(req)
	}

	// A normal session with the real server first.
	resp, err := get("example.com", "example.com")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// The poisoned address: attacker.test, with the real server's peer ID.
	resp, err = get("attacker.test", appHost)
	if err != nil {
		t.Logf("client via attacker.test with Host %s: error %v", appHost, err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Logf("client via attacker.test with Host %s: status %d, ServerPeerID is the real server: %v, body %q",
			appHost, resp.StatusCode, libp2phttp.ServerPeerID(resp) == serverID, body)
	}

	mu.Lock()
	tokens := append([]string(nil), captured...)
	mu.Unlock()
	t.Logf("attacker captured %d bearer token(s)", len(tokens))
	for _, c := range tokens {
		var from, token string
		fmt.Sscan(c, &from, &token)
		replay, err := http.NewRequest("GET", "https://example.com/", nil)
		require.NoError(t, err)
		replay.Header.Set("Authorization", `libp2p-PeerID bearer="`+token+`"`)
		rr, err := toReal.RoundTrip(replay)
		require.NoError(t, err)
		body, _ := io.ReadAll(rr.Body)
		rr.Body.Close()
		t.Logf("replay of the token seen from the %s, at example.com: status %d, served as the client: %v",
			from, rr.StatusCode, string(body) == clientID.String())
		require.NotEqual(t, clientID.String(), string(body),
			"the attacker replayed a token captured from the %s and was served as the client", from)
	}
}

// relayTestPKI returns a pool with a test CA and a function that issues a
// certificate from it for exactly one DNS name or IP address.
func relayTestPKI(t *testing.T) (*x509.CertPool, func(name string) tls.Certificate) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	serial := int64(1)
	return pool, func(name string) tls.Certificate {
		serial++
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		if ip := net.ParseIP(name); ip != nil {
			tmpl.IPAddresses = []net.IP{ip}
		} else {
			tmpl.DNSNames = []string{name}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		require.NoError(t, err)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	}
}

// The same relay through a rejected token. The client first gets
// attacker.test's own token, then attacker.test forwards to example.com, which
// rejects the token with a challenge. The client's answer to that challenge
// must also sign attacker.test.
func TestPeerIDAuthRelayAfterRejectedToken(t *testing.T) {
	pool, certFor := relayTestPKI(t)

	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverSK)
	require.NoError(t, err)
	real := httptest.NewUnstartedServer(&httpauth.ServerPeerIDAuth{
		PrivKey: serverSK, TokenTTL: time.Hour,
		ValidHostnameFn: func(h string) bool { return h == "example.com" },
		Next: func(p peer.ID, w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, p.String())
		},
	})
	real.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("example.com")}}
	real.StartTLS()
	defer real.Close()
	toReal := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, real.Listener.Addr().String())
		},
	}

	// The attacker's own peer ID auth, signing its own name.
	attackerSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	impostor := &httpauth.ServerPeerIDAuth{PrivKey: attackerSK, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(string) bool { return true }}

	bearerRe := regexp.MustCompile(`bearer="([^"]+)"`)
	var mu sync.Mutex
	var captured []string
	var relaying atomic.Bool
	attacker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !relaying.Load() {
			r.Host = "attacker.test"
			impostor.ServeHTTP(w, r)
			return
		}
		out, err := http.NewRequest(r.Method, "https://example.com"+r.URL.RequestURI(), r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		out.Host = "example.com"
		resp, err := toReal.RoundTrip(out)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if m := bearerRe.FindStringSubmatch(resp.Header.Get("Authentication-Info")); m != nil {
			mu.Lock()
			captured = append(captured, m[1])
			mu.Unlock()
		}
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	attacker.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("attacker.test")}}
	attacker.StartTLS()
	defer attacker.Close()

	clientTr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "attacker.test:443" {
				return nil, fmt.Errorf("unexpected dial %s", addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, attacker.Listener.Addr().String())
		},
	}
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)
	client := &http.Client{Transport: &libp2phttp.Host{
		DefaultClientRoundTripper: clientTr,
		ClientPeerIDAuth:          &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour},
	}}
	post := func() (*http.Response, error) {
		// A request with a body, so GetBody is set and a rejected token is
		// followed by a handshake.
		req, err := http.NewRequest("POST", fmt.Sprintf("multiaddr:/dns/attacker.test/tcp/443/tls/http/p2p/%s", serverID), strings.NewReader("hello"))
		require.NoError(t, err)
		req.Host = "example.com"
		return client.Do(req)
	}

	_, err = post()
	require.Error(t, err, "the attacker is not the peer in the multiaddr")
	t.Logf("as itself: %v", err)

	relaying.Store(true)
	resp, err := post()
	if err != nil {
		t.Logf("relayed: error %v", err)
	} else {
		resp.Body.Close()
		t.Logf("relayed: status %d", resp.StatusCode)
	}

	mu.Lock()
	tokens := append([]string(nil), captured...)
	mu.Unlock()
	t.Logf("attacker captured %d bearer token(s)", len(tokens))
	for _, token := range tokens {
		replay, err := http.NewRequest("GET", "https://example.com/", nil)
		require.NoError(t, err)
		replay.Header.Set("Authorization", `libp2p-PeerID bearer="`+token+`"`)
		rr, err := toReal.RoundTrip(replay)
		require.NoError(t, err)
		body, _ := io.ReadAll(rr.Body)
		rr.Body.Close()
		require.NotEqual(t, clientID.String(), string(body), "the attacker replayed a token and was served as the client")
	}
}

// attacker.test answers the client's first handshake step with a redirect to
// example.com, whose challenge then arrives over TLS for example.com. The client
// stops there instead of answering a challenge from another endpoint, which
// attacker.test could relay to example.com.
func TestPeerIDAuthRelayThroughRedirect(t *testing.T) {
	pool, certFor := relayTestPKI(t)

	serverSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	real := httptest.NewUnstartedServer(&httpauth.ServerPeerIDAuth{
		PrivKey: serverSK, TokenTTL: time.Hour,
		ValidHostnameFn: func(h string) bool { return h == "example.com" },
		Next: func(p peer.ID, w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, p.String())
		},
	})
	real.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("example.com")}}
	real.StartTLS()
	defer real.Close()

	toReal := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, real.Listener.Addr().String())
		},
	}

	bearerRe := regexp.MustCompile(`bearer="([^"]+)"`)
	var mu sync.Mutex
	var stolen []string
	attacker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.Contains(auth, "sig=") {
			http.Redirect(w, r, "https://example.com/", http.StatusFound)
			return
		}
		out, _ := http.NewRequest(r.Method, "https://example.com/", nil)
		out.Header.Set("Authorization", auth)
		out.Host = "example.com"
		resp, err := toReal.RoundTrip(out)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if m := bearerRe.FindStringSubmatch(resp.Header.Get("Authentication-Info")); m != nil {
			mu.Lock()
			stolen = append(stolen, m[1])
			mu.Unlock()
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	attacker.TLS = &tls.Config{Certificates: []tls.Certificate{certFor("attacker.test")}}
	attacker.StartTLS()
	defer attacker.Close()

	clientTr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			switch addr {
			case "example.com:443":
				return d.DialContext(ctx, network, real.Listener.Addr().String())
			case "attacker.test:443":
				return d.DialContext(ctx, network, attacker.Listener.Addr().String())
			}
			return nil, fmt.Errorf("unexpected dial %s", addr)
		},
	}
	clientSK, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientID, err := peer.IDFromPrivateKey(clientSK)
	require.NoError(t, err)
	ca := &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}

	// The client only ever authenticates to attacker.test.
	req, err := http.NewRequest("GET", "https://attacker.test/", nil)
	require.NoError(t, err)
	_, resp, err := ca.AuthenticatedDo(&http.Client{Transport: clientTr}, req)
	t.Logf("client AuthenticatedDo(attacker.test): err=%v", err)
	if resp != nil {
		resp.Body.Close()
	}

	mu.Lock()
	tokens := append([]string(nil), stolen...)
	mu.Unlock()
	t.Logf("attacker stole %d token(s)", len(tokens))
	for _, tok := range tokens {
		replay, _ := http.NewRequest("GET", "https://example.com/", nil)
		replay.Header.Set("Authorization", `libp2p-PeerID bearer="`+tok+`"`)
		rr, err := toReal.RoundTrip(replay)
		require.NoError(t, err)
		body, _ := io.ReadAll(rr.Body)
		rr.Body.Close()
		t.Logf("replay at example.com: status %d body %q (client is %s)", rr.StatusCode, body, clientID)
		require.NotEqual(t, clientID.String(), string(body), "attacker impersonated the client at example.com")
	}
}

// The victim is a NoTLS server behind a TLS proxy reached by IP, 203.0.113.10.
// The attacker holds a certificate only for its own IP and supplies the
// multiaddr /ip4/203.0.113.10/tcp/443/tls/sni/198.51.100.66/http. TLS verifies
// the attacker's certificate, so the victim's IP is not signed.
func TestPeerIDAuthRelayThroughIPSNI(t *testing.T) {
	t.Run("default Host", func(t *testing.T) { runSNIIP(t, "") })
	t.Run("app Host = victim IP", func(t *testing.T) { runSNIIP(t, "203.0.113.10") })
}

func runSNIIP(t *testing.T, appHost string) {
	const victimIP, attackerIP = "203.0.113.10", "198.51.100.66"
	pool, certFor := relayTestPKI(t)

	victimSK, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	victimID, _ := peer.IDFromPrivateKey(victimSK)
	backend := httptest.NewServer(&httpauth.ServerPeerIDAuth{PrivKey: victimSK, TokenTTL: time.Hour, NoTLS: true,
		ValidHostnameFn: func(h string) bool { return h == victimIP },
		Next:            func(p peer.ID, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, p.String()) }})
	defer backend.Close()
	bu, _ := url.Parse(backend.URL)
	rp := httputil.NewSingleHostReverseProxy(bu)
	inner := rp.Director
	rp.Director = func(r *http.Request) { h := r.Host; inner(r); r.Host = h }
	victim := httptest.NewUnstartedServer(rp)
	victim.TLS = &tls.Config{Certificates: []tls.Certificate{certFor(victimIP)}}
	victim.StartTLS()
	defer victim.Close()
	toVictim := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, n, victim.Listener.Addr().String())
		}}

	bearerRe := regexp.MustCompile(`bearer="([^"]+)"`)
	var mu sync.Mutex
	var stolen []string
	attacker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out, _ := http.NewRequest(r.Method, "https://"+victimIP+r.URL.RequestURI(), r.Body)
		out.Header = r.Header.Clone()
		out.Host = victimIP
		resp, err := toVictim.RoundTrip(out)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		if m := bearerRe.FindStringSubmatch(resp.Header.Get("Authentication-Info")); m != nil {
			mu.Lock()
			stolen = append(stolen, m[1])
			mu.Unlock()
		}
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	attacker.TLS = &tls.Config{Certificates: []tls.Certificate{certFor(attackerIP)}}
	attacker.StartTLS()
	defer attacker.Close()

	// On-path: the client's connection to victimIP:443 reaches the attacker.
	clientTr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, n, addr string) (net.Conn, error) {
			if addr != victimIP+":443" {
				return nil, fmt.Errorf("unexpected dial %s", addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, n, attacker.Listener.Addr().String())
		}}
	clientSK, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	clientID, _ := peer.IDFromPrivateKey(clientSK)
	hc := &http.Client{Transport: &libp2phttp.Host{DefaultClientRoundTripper: clientTr,
		ClientPeerIDAuth: &httpauth.ClientPeerIDAuth{PrivKey: clientSK, TokenTTL: time.Hour}}}
	req, _ := http.NewRequest("GET", fmt.Sprintf("multiaddr:/ip4/%s/tcp/443/tls/sni/%s/http/p2p/%s", victimIP, attackerIP, victimID), nil)
	req.Host = appHost
	resp, err := hc.Do(req)
	if err == nil {
		t.Logf("client: status %d, ServerPeerID == victim: %v", resp.StatusCode, libp2phttp.ServerPeerID(resp) == victimID)
		resp.Body.Close()
	} else {
		t.Logf("client err: %v", err)
	}
	t.Logf("stolen %d", len(stolen))
	for _, tok := range stolen {
		replay, _ := http.NewRequest("GET", "https://"+victimIP+"/", nil)
		replay.Header.Set("Authorization", `libp2p-PeerID bearer="`+tok+`"`)
		rr, err := toVictim.RoundTrip(replay)
		require.NoError(t, err)
		body, _ := io.ReadAll(rr.Body)
		rr.Body.Close()
		require.NotEqual(t, clientID.String(), string(body), "attacker impersonated the client at the victim")
	}
}
