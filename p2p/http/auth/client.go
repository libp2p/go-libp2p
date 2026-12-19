package httppeeridauth

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/http/auth/internal/handshake"
)

type ClientPeerIDAuth struct {
	PrivKey  crypto.PrivKey
	TokenTTL time.Duration

	tm tokenMap
}

type clientAsRoundTripper struct {
	*http.Client
}

func (c clientAsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.Client.Do(req)
}

// AuthenticatedDo is like http.Client.Do, but it does the libp2p peer ID auth
// handshake if needed.
//
// It is recommended to pass in an http.Request with `GetBody` set, so that this
// method can retry sending the request in case a previously used token has
// expired.
//
// If the client follows a redirect to another endpoint, the returned peer ID is
// empty, since the server that sent the response was not authenticated.
func (a *ClientPeerIDAuth) AuthenticatedDo(client *http.Client, req *http.Request) (peer.ID, *http.Response, error) {
	var leftEndpoint bool
	p, resp, err := a.AuthenticateWithRoundTripper(clientAsRoundTripper{dropAuthOnCrossEndpointRedirect(client, &leftEndpoint)}, req)
	if leftEndpoint {
		p = ""
	}
	return p, resp, err
}

// dropAuthOnCrossEndpointRedirect returns a shallow copy of client whose
// CheckRedirect strips the Authorization header whenever a redirect leaves the
// endpoint the bearer token was issued for. net/http keeps that header across
// redirects to the same host and its subdomains, regardless of scheme or port,
// which would send the token to another server (a subdomain, or the same host
// over plain http). The client's own CheckRedirect and redirect limit are kept.
// leftEndpoint reports whether the last redirect followed went to another
// endpoint, whose server was then never authenticated.
func dropAuthOnCrossEndpointRedirect(client *http.Client, leftEndpoint *bool) *http.Client {
	userCheck := client.CheckRedirect
	guarded := *client
	guarded.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// via[0] is the original request; net/http never passes an empty via.
		same := sameAuthEndpoint(via[0].URL, req.URL)
		if !same {
			req.Header.Del("Authorization")
		}
		var err error
		if userCheck != nil {
			err = userCheck(req, via)
		} else if len(via) >= 10 {
			// Reproduce net/http's default redirect limit, which setting
			// CheckRedirect replaces.
			err = errors.New("stopped after 10 redirects")
		}
		if err == nil {
			*leftEndpoint = !same
		}
		return err
	}
	return &guarded
}

// sameAuthEndpoint reports whether a and b are the same scheme, host and port,
// so a bearer token obtained from a may be reused with b. An absolute URL
// without a host, like a multiaddr: URL, doesn't name the server it reaches
// in a way this can compare, so it never matches.
func sameAuthEndpoint(a, b *url.URL) bool {
	if a.Scheme != "" && a.Host == "" {
		return false
	}
	return a.Scheme == b.Scheme && canonicalHostPort(a) == canonicalHostPort(b)
}

func canonicalHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return u.Hostname() + ":" + port
}

// AuthenticateWithRoundTripper runs the peer ID auth handshake if needed, sending
// req through rt, and reuses a previously obtained bearer token only with the
// endpoint the token was obtained from. That endpoint is identified from rt and req.
//
// A bearer token does not authenticate the server, so it must never be sent to a
// different endpoint that merely claims the same Host. When rt chooses the endpoint
// itself instead of taking it from req.URL (for example a round tripper for a
// specific server, or one dialing a multiaddr with its own TLS server name), it
// reports that endpoint through a PeerIDAuthEndpoint() (scheme, target,
// tlsServerName string) method, and the token is keyed on it. A wrapper that
// embeds http.RoundTripper (such as struct{ http.RoundTripper }) does not forward
// that method, so the key falls back to req.URL. Endpoints with the same URL then
// share a token: two that differ only in TLS server name, or two peers reached
// over libp2p streams, whose round tripper ignores the URL host. A wrapper that
// must keep tokens endpoint-scoped should forward PeerIDAuthEndpoint.
func (a *ClientPeerIDAuth) AuthenticateWithRoundTripper(rt http.RoundTripper, req *http.Request) (peer.ID, *http.Response, error) {
	return a.AuthenticateServerWithRoundTripper(rt, req, "")
}

// AuthenticateServerWithRoundTripper is like AuthenticateWithRoundTripper, but
// fails unless the server proves it is serverID; a server presenting another
// key fails with sec.ErrPeerIDMismatch. Only the body waits for the server to
// be verified; the method, URL and headers are sent with the first request. It
// doesn't use cached bearer tokens, since a server accepting one doesn't prove
// who it is, but it stores the token it gets. An empty serverID accepts any
// server.
func (a *ClientPeerIDAuth) AuthenticateServerWithRoundTripper(rt http.RoundTripper, req *http.Request, serverID peer.ID) (peer.ID, *http.Response, error) {
	hostname := req.Host
	// Tokens are only reused with the endpoint they were obtained from. A bearer
	// token doesn't authenticate the server, so sending it to a different
	// endpoint that claims the same Host would leak it. Tokens are only stored
	// for a known endpoint, so a request without one never gets a token.
	key, reusable := tokenKeyFor(rt, req)
	ti, hasToken := a.tm.get(key, a.TokenTTL)
	handshake := handshake.PeerIDAuthHandshakeClient{
		Hostname:         hostname,
		PrivKey:          a.PrivKey,
		ExpectedServerID: serverID,
	}

	if hasToken && serverID == "" {
		// We have a token. Attempt to use that, but fallback to server initiated challenge if it fails.
		peer, resp, err := a.doWithToken(rt, req, key, ti)
		switch {
		case err == nil:
			return peer, resp, nil
		case errors.Is(err, errTokenRejected):
			// Token was rejected, we need to re-authenticate
			break
		default:
			return "", nil, err
		}

		// Token didn't work, we need to re-authenticate.
		// Run the server-initiated handshake
		req = req.Clone(req.Context())
		req.Body, err = req.GetBody()
		if err != nil {
			return "", nil, err
		}

		handshake.ParseHeader(resp.Header)
		bindHostnameToTLS(&handshake, resp)
	} else {
		// We didn't have a handshake token, so we initiate the handshake.
		// If our token was rejected, the server initiates the handshake.
		handshake.SetInitiateChallenge()
		// Clear the body on a copy: http.Client builds a 307 or 308 redirect
		// from the caller's request.
		req = req.Clone(req.Context())
	}

	serverPeerID, resp, err := a.runHandshake(rt, req, clearBody(req), &handshake)
	if err != nil {
		return "", nil, fmt.Errorf("failed to run handshake: %w", err)
	}
	// The token is missing when the final response didn't come from the auth
	// handler, e.g. after a redirect to a public page. A token in the response
	// of another endpoint, reached by a redirect, is not this endpoint's.
	if token := handshake.BearerToken(); reusable && token != "" && !redirectedAway(req, resp) {
		a.tm.set(key, tokenInfo{
			token:      token,
			insertedAt: time.Now(),
			peerID:     serverPeerID,
		})
	}
	return serverPeerID, resp, nil
}

// endpointRoundTripper is implemented by round trippers that pick the endpoint
// themselves instead of taking it from req.URL, like libp2phttp's constrained
// round trippers.
type endpointRoundTripper interface {
	PeerIDAuthEndpoint() (scheme, target, tlsServerName string)
}

// tokenKeyFor returns the key for a token used with req sent through rt. It
// reports false when the endpoint is unknown, as with a relative URL, and the
// token must not be reused.
func tokenKeyFor(rt http.RoundTripper, req *http.Request) (tokenKey, bool) {
	if req.URL == nil {
		return tokenKey{hostname: req.Host}, false
	}
	// With AuthenticatedDo, the client's transport decides the endpoint.
	if c, ok := rt.(clientAsRoundTripper); ok {
		rt = c.Client.Transport
	}
	// The transport's TLS config is not read: net/http sets it on first use,
	// so reading it here would race with another request on the same transport.
	key := tokenKey{hostname: req.Host, scheme: req.URL.Scheme, target: req.URL.Host}
	if e, ok := rt.(endpointRoundTripper); ok {
		key.scheme, key.target, key.tlsServerName = e.PeerIDAuthEndpoint()
	} else if key.target != "" {
		// net/http dials the URL host on the scheme's default port and, for
		// https, uses its hostname as the TLS server name. Canonicalize so a
		// request by URL and one through a round tripper that dials the same
		// endpoint (a multiaddr with the same host and port) share a token. A
		// ServerName set on the transport is not read (see above): the key
		// records the URL hostname, which is the TLS server name net/http uses
		// unless the transport overrides it.
		key.target = canonicalHostPort(req.URL)
		if key.scheme == "https" {
			key.tlsServerName = req.URL.Hostname()
		}
	}
	return key, key.target != ""
}

// HasToken reports whether the client holds a token for hostname from any endpoint.
func (a *ClientPeerIDAuth) HasToken(hostname string) bool {
	return a.tm.hasHostname(hostname, a.TokenTTL)
}

// HasTokenForRequest reports whether the client holds a token obtained from the
// endpoint that req would be sent to through rt. A token is only ever sent to
// the endpoint it was obtained from, so this is the condition under which an
// opportunistic request can be authenticated by reusing a token, rather than by
// running a handshake against an endpoint that may not be the one authenticated.
func (a *ClientPeerIDAuth) HasTokenForRequest(rt http.RoundTripper, req *http.Request) bool {
	key, _ := tokenKeyFor(rt, req)
	_, ok := a.tm.get(key, a.TokenTTL)
	return ok
}

func (a *ClientPeerIDAuth) runHandshake(rt http.RoundTripper, req *http.Request, b bodyMeta, hs *handshake.PeerIDAuthHandshakeClient) (peer.ID, *http.Response, error) {
	maxSteps := 5 // Avoid infinite loops in case of buggy handshake. Shouldn't happen.
	var resp *http.Response

	sentBody := false
	defer func() {
		// The transport closes the body once it's sent. Until then, we must.
		if !sentBody && b.body != nil {
			b.body.Close()
		}
	}()

	err := hs.Run()
	if err != nil {
		return "", nil, err
	}

	for !hs.HandshakeDone() || !sentBody {
		if resp != nil && resp.Body != nil {
			// If there was a prior response, close it.
			resp.Body.Close()
			resp = nil
		}
		if maxSteps--; maxSteps < 0 {
			return "", nil, errors.New("handshake took too many steps")
		}

		req = req.Clone(req.Context())
		hs.AddHeader(req.Header)
		if hs.ServerAuthenticated() {
			sentBody = true
			b.setBody(req)
		}

		resp, err = rt.RoundTrip(req)
		if err != nil {
			return "", nil, err
		}
		if !hs.ServerAuthenticated() && redirectedAway(req, resp) {
			// The challenge is from another endpoint, but the answer would go to
			// req's endpoint, which could relay it there.
			resp.Body.Close()
			return "", nil, errors.New("redirected to another endpoint before the server was authenticated")
		}

		hs.ParseHeader(resp.Header)
		bindHostnameToTLS(hs, resp)
		err = hs.Run()
		if err != nil {
			resp.Body.Close()
			return "", nil, err
		}
	}

	p, err := hs.PeerID()
	if err != nil {
		resp.Body.Close()
		return "", nil, err
	}
	return p, resp, nil
}

// bindHostnameToTLS makes the handshake sign the name of the server TLS
// verified for an https request, so a server that terminated TLS under its own
// name can't relay the handshake to the server named in req.Host. req.Host is
// kept when its host part names that server. For an IP address, which has no
// server name, the dialed IP counts only if the certificate covers it. Without
// TLS to the server (plain http, also through an https proxy, or a libp2p
// stream) req.Host is signed.
func bindHostnameToTLS(hs *handshake.PeerIDAuthHandshakeClient, resp *http.Response) {
	if resp.TLS == nil || resp.Request.URL.Scheme != "https" {
		return
	}
	verified := resp.TLS.ServerName
	if verified == "" {
		// The certificate was verified against the transport's ServerName,
		// which may be another IP (a multiaddr's /sni/).
		if ip := resp.Request.URL.Hostname(); net.ParseIP(ip) != nil && resp.TLS.PeerCertificates[0].VerifyHostname(ip) == nil {
			verified = ip
		}
	}
	if !strings.EqualFold(hostPart(hs.Hostname), verified) {
		hs.Hostname = verified
	}
}

// hostPart returns the host of a Host header value, without the port, IPv6
// brackets or a trailing dot, to compare with a TLS server name.
func hostPart(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.TrimSuffix(host, ".")
}

// redirectedAway reports whether resp came from another endpoint than sent
// after a redirect this client followed. A copy of sent (http.Client makes one
// for a Timeout) and a request an outer client redirected share sent's Response.
func redirectedAway(sent *http.Request, resp *http.Response) bool {
	last := resp.Request
	if last == nil || last.Response == sent.Response {
		return false
	}
	return !sameAuthEndpoint(sent.URL, last.URL)
}

var errTokenRejected = errors.New("token rejected")

func (a *ClientPeerIDAuth) doWithToken(rt http.RoundTripper, req *http.Request, key tokenKey, ti tokenInfo) (peer.ID, *http.Response, error) {
	// Try to make the request with the token. Set it on a copy, so the token is
	// not left on the caller's request, which may later be sent elsewhere.
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", ti.token)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return "", nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized || redirectedAway(req, resp) {
		// Our token is still valid, or the 401 came from another endpoint after
		// a redirect, which is not a rejection of our token.
		return ti.peerID, resp, nil
	}
	// The server rejected the cached token (expired, or no longer accepted). Drop
	// it from the cache so it is not replayed. On the retry path below the fresh
	// handshake would overwrite it anyway; the delete matters when we can't retry
	// (GetBody is nil), where it stops every later request to this endpoint from
	// re-sending a token the server already refused and failing the same way.
	a.tm.delete(key)
	if req.GetBody == nil {
		// We can't retry this request, since there is no body to resend. Close the
		// challenge response so it isn't leaked, and report the failure. The token
		// has been evicted, so the caller's next request to this endpoint runs a
		// fresh handshake instead of replaying the rejected token.
		resp.Body.Close()
		return "", nil, errors.New("expired token. Couldn't run handshake because req.GetBody is nil")
	}
	resp.Body.Close()

	return "", resp, errTokenRejected
}

type bodyMeta struct {
	body          io.ReadCloser
	contentLength int64
	getBody       func() (io.ReadCloser, error)
}

func clearBody(req *http.Request) bodyMeta {
	defer func() {
		req.Body = nil
		req.ContentLength = 0
		req.GetBody = nil
	}()
	return bodyMeta{body: req.Body, contentLength: req.ContentLength, getBody: req.GetBody}
}

func (b *bodyMeta) setBody(req *http.Request) {
	req.Body = b.body
	req.ContentLength = b.contentLength
	req.GetBody = b.getBody
}

type tokenInfo struct {
	token      string
	insertedAt time.Time
	peerID     peer.ID
}

// tokenKey binds a token to the Host it was issued for and the endpoint
// (scheme, req.URL.Host and TLS server name) it was obtained from, so a token
// obtained over https is not reused for a plain http request.
type tokenKey struct {
	hostname      string
	scheme        string
	target        string
	tlsServerName string
}

type tokenMap struct {
	tokenMapMu sync.Mutex
	tokenMap   map[tokenKey]tokenInfo
	// newest is the latest insertedAt among each hostname's tokens. A token is
	// removed once expired (get), which leaves newest correct, or once rejected
	// (delete), which recomputes it. So a hostname has an unexpired token exactly
	// when its newest one is unexpired, and hasHostname needs no scan.
	newest map[string]time.Time
}

func (tm *tokenMap) get(key tokenKey, ttl time.Duration) (tokenInfo, bool) {
	tm.tokenMapMu.Lock()
	defer tm.tokenMapMu.Unlock()

	ti, ok := tm.tokenMap[key]
	if ok && ttl != 0 && time.Since(ti.insertedAt) > ttl {
		delete(tm.tokenMap, key)
		if time.Since(tm.newest[key.hostname]) > ttl {
			delete(tm.newest, key.hostname)
		}
		return tokenInfo{}, false
	}
	return ti, ok
}

// delete removes the token for key after the server rejected it, and recomputes
// newest so HasToken doesn't report it. The scan only runs on a rejection.
func (tm *tokenMap) delete(key tokenKey) {
	tm.tokenMapMu.Lock()
	defer tm.tokenMapMu.Unlock()
	delete(tm.tokenMap, key)
	var newest time.Time
	for k, ti := range tm.tokenMap {
		if k.hostname == key.hostname && ti.insertedAt.After(newest) {
			newest = ti.insertedAt
		}
	}
	if newest.IsZero() {
		delete(tm.newest, key.hostname)
	} else {
		tm.newest[key.hostname] = newest
	}
}

func (tm *tokenMap) hasHostname(hostname string, ttl time.Duration) bool {
	tm.tokenMapMu.Lock()
	defer tm.tokenMapMu.Unlock()

	t, ok := tm.newest[hostname]
	return ok && (ttl == 0 || time.Since(t) <= ttl)
}

func (tm *tokenMap) set(key tokenKey, ti tokenInfo) {
	tm.tokenMapMu.Lock()
	defer tm.tokenMapMu.Unlock()
	if tm.tokenMap == nil {
		tm.tokenMap = make(map[tokenKey]tokenInfo)
		tm.newest = make(map[string]time.Time)
	}
	tm.tokenMap[key] = ti
	if t, ok := tm.newest[key.hostname]; !ok || ti.insertedAt.After(t) {
		tm.newest[key.hostname] = ti.insertedAt
	}
}
