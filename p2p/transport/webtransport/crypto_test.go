package libp2pwebtransport

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand"
	"net"
	"sync/atomic"
	"testing"
	"time"

	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/transport/quicreuse"

	ma "github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multihash"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/require"
)

func sha256Multihash(t *testing.T, b []byte) multihash.DecodedMultihash {
	t.Helper()
	hash := sha256.Sum256(b)
	h, err := multihash.Encode(hash[:], multihash.SHA2_256)
	require.NoError(t, err)
	dh, err := multihash.Decode(h)
	require.NoError(t, err)
	return *dh
}

func generateCertWithKey(t *testing.T, key crypto.PrivateKey, start, end time.Time) *x509.Certificate {
	t.Helper()
	serial := new(big.Int).SetUint64(max(mrand.Uint64(), 1))
	certTempl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{},
		NotBefore:             start,
		NotAfter:              end,
		IsCA:                  true,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caBytes, err := x509.CreateCertificate(rand.Reader, certTempl, certTempl, key.(interface{ Public() crypto.PublicKey }).Public(), key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caBytes)
	require.NoError(t, err)
	return ca
}

func TestCertificateVerification(t *testing.T) {
	now := time.Now()
	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)

	t.Run("accepting a valid cert", func(t *testing.T) {
		validCert := generateCertWithKey(t, ecdsaKey, now, now.Add(14*24*time.Hour))
		require.NoError(t, verifyRawCerts([][]byte{validCert.Raw}, []multihash.DecodedMultihash{sha256Multihash(t, validCert.Raw)}))
	})

	for _, tc := range [...]struct {
		name   string
		cert   *x509.Certificate
		errStr string
	}{
		{
			name:   "validitity period too long",
			cert:   generateCertWithKey(t, ecdsaKey, now, now.Add(15*24*time.Hour)),
			errStr: "cert must not be valid for longer than 14 days",
		},
		{
			name:   "uses RSA key",
			cert:   generateCertWithKey(t, rsaKey, now, now.Add(14*24*time.Hour)),
			errStr: "RSA",
		},
		{
			name:   "expired certificate",
			cert:   generateCertWithKey(t, ecdsaKey, now.Add(-14*24*time.Hour), now),
			errStr: "cert not valid",
		},
		{
			name:   "not yet valid",
			cert:   generateCertWithKey(t, ecdsaKey, now.Add(time.Hour), now.Add(time.Hour+14*24*time.Hour)),
			errStr: "cert not valid",
		},
	} {
		t.Run(fmt.Sprintf("rejecting invalid certificates: %s", tc.name), func(t *testing.T) {
			err := verifyRawCerts([][]byte{tc.cert.Raw}, []multihash.DecodedMultihash{sha256Multihash(t, tc.cert.Raw)})
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.errStr)
		})
	}

	for _, tc := range [...]struct {
		name   string
		certs  [][]byte
		hashes []multihash.DecodedMultihash
		errStr string
	}{
		{
			name:   "no certificates",
			hashes: []multihash.DecodedMultihash{sha256Multihash(t, []byte("foobar"))},
			errStr: "no cert",
		},
		{
			name:   "certificate not parseable",
			certs:  [][]byte{[]byte("foobar")},
			hashes: []multihash.DecodedMultihash{sha256Multihash(t, []byte("foobar"))},
			errStr: "x509: malformed certificate",
		},
		{
			name:   "hash mismatch",
			certs:  [][]byte{generateCertWithKey(t, ecdsaKey, now, now.Add(15*24*time.Hour)).Raw},
			hashes: []multihash.DecodedMultihash{sha256Multihash(t, []byte("foobar"))},
			errStr: "cert hash not found",
		},
	} {
		t.Run(fmt.Sprintf("rejecting invalid certificates: %s", tc.name), func(t *testing.T) {
			err := verifyRawCerts(tc.certs, tc.hashes)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.errStr)
		})
	}
}

// The certhash must match the leaf, the certificate whose key signs the TLS
// handshake, and not a certificate appended after it.
func TestCertificateVerificationChecksLeaf(t *testing.T) {
	now := time.Now()
	pinnedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pinned := generateCertWithKey(t, pinnedKey, now, now.Add(14*24*time.Hour))
	other := generateCertWithKey(t, otherKey, now, now.Add(14*24*time.Hour))
	hashes := []multihash.DecodedMultihash{sha256Multihash(t, pinned.Raw)}

	require.NoError(t, verifyRawCerts([][]byte{pinned.Raw, other.Raw}, hashes))

	err = verifyRawCerts([][]byte{other.Raw, pinned.Raw}, hashes)
	require.ErrorAs(t, err, &ErrCertHashMismatch{})

	// The validity checks apply to the leaf too.
	longLived := generateCertWithKey(t, otherKey, now, now.Add(15*24*time.Hour))
	err = verifyRawCerts([][]byte{longLived.Raw, pinned.Raw}, []multihash.DecodedMultihash{sha256Multihash(t, longLived.Raw)})
	require.ErrorContains(t, err, "cert must not be valid for longer than 14 days")
}

// A dial must fail in the TLS handshake when the server's leaf certificate
// isn't the pinned one, even if the pinned certificate is sent after it.
func TestDialRejectsPinnedCertBehindOtherLeaf(t *testing.T) {
	now := time.Now()
	pinnedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pinned := generateCertWithKey(t, pinnedKey, now, now.Add(14*24*time.Hour))
	leaf := generateCertWithKey(t, leafKey, now, now.Add(14*24*time.Hour))

	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw, pinned.Raw}, PrivateKey: leafKey}},
		NextProtos:   []string{http3.NextProtoH3},
	}, nil)
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			if _, err := ln.Accept(context.Background()); err != nil {
				return
			}
		}
	}()

	clientKey, _, err := ic.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	cm, err := quicreuse.NewConnManager(quic.StatelessResetKey{}, quic.TokenGeneratorKey{})
	require.NoError(t, err)
	defer cm.Close()
	tr, err := New(clientKey, nil, cm, nil, &network.NullResourceManager{})
	require.NoError(t, err)
	defer tr.(io.Closer).Close()

	hash := sha256.Sum256(pinned.Raw)
	certhash, err := addrComponentForCert(hash[:])
	require.NoError(t, err)
	addr := ma.StringCast(fmt.Sprintf("/ip4/127.0.0.1/udp/%d/quic-v1/webtransport", ln.Addr().(*net.UDPAddr).Port)).Encapsulate(certhash)
	serverID, err := peer.IDFromPrivateKey(clientKey) // any peer ID; the dial must fail before it matters
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = tr.Dial(ctx, addr, serverID)
	var mismatch ErrCertHashMismatch
	require.ErrorAs(t, err, &mismatch)
}

// An RSA key is rejected however the certificate is signed.
func TestCertificateVerificationRejectsRSAKey(t *testing.T) {
	now := time.Now()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	templ := &x509.Certificate{
		SerialNumber:       big.NewInt(1),
		NotBefore:          now,
		NotAfter:           now.Add(14 * 24 * time.Hour),
		SignatureAlgorithm: x509.SHA256WithRSAPSS,
	}
	der, err := x509.CreateCertificate(rand.Reader, templ, templ, rsaKey.Public(), rsaKey)
	require.NoError(t, err)
	err = verifyRawCerts([][]byte{der}, []multihash.DecodedMultihash{sha256Multihash(t, der)})
	require.ErrorContains(t, err, "RSA")
}

// The certhash is checked on every dial, including one that resumes an
// earlier TLS session.
func TestCertHashCheckedOnResumedSession(t *testing.T) {
	now := time.Now()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := generateCertWithKey(t, key, now, now.Add(14*24*time.Hour))
	// A plain QUIC server: it completes the TLS handshake and issues session tickets.
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}},
		NextProtos:   []string{http3.NextProtoH3},
	}, &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true})
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			if _, err := ln.Accept(context.Background()); err != nil {
				return
			}
		}
	}()

	clientKey, _, err := ic.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(clientKey) // any peer ID; these dials never get that far
	require.NoError(t, err)
	cm, err := quicreuse.NewConnManager(quic.StatelessResetKey{}, quic.TokenGeneratorKey{})
	require.NoError(t, err)
	defer cm.Close()
	cache := &countingSessionCache{ClientSessionCache: tls.NewLRUClientSessionCache(8)}
	cl, err := New(clientKey, nil, cm, nil, &network.NullResourceManager{},
		WithTLSClientConfig(&tls.Config{ClientSessionCache: cache}))
	require.NoError(t, err)
	defer cl.(io.Closer).Close()

	base := ma.StringCast(fmt.Sprintf("/ip4/127.0.0.1/udp/%d/quic-v1/webtransport", ln.Addr().(*net.UDPAddr).Port))
	dial := func(pinned []byte) error {
		hash := sha256.Sum256(pinned)
		certhash, err := addrComponentForCert(hash[:])
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err = cl.Dial(ctx, base.Encapsulate(certhash), serverID)
		return err
	}

	// The first dial pins the right certificate, so TLS succeeds and a ticket is
	// stored. It fails later, as the server doesn't speak WebTransport.
	var mismatch ErrCertHashMismatch
	err = dial(cert.Raw)
	require.Error(t, err)
	require.False(t, errors.As(err, &mismatch), "first dial failed the certhash check: %v", err)
	require.Eventually(t, func() bool { return cache.puts.Load() > 0 }, 5*time.Second, 10*time.Millisecond, "no session ticket stored")

	// The second dial pins a different certificate and must fail the check,
	// whether or not the session is resumed.
	err = dial([]byte("foobar"))
	require.ErrorAs(t, err, &mismatch)
}

type countingSessionCache struct {
	tls.ClientSessionCache
	puts atomic.Int32
}

func (c *countingSessionCache) Put(key string, cs *tls.ClientSessionState) {
	if cs != nil {
		c.puts.Add(1)
	}
	c.ClientSessionCache.Put(key, cs)
}

func TestDeterministicCertHashes(t *testing.T) {
	// Run this test 1000 times since we want to make sure the signatures are deterministic
	runs := 1000
	for range runs {
		zeroSeed := [32]byte{}
		priv, _, err := ic.GenerateEd25519Key(bytes.NewReader(zeroSeed[:]))
		require.NoError(t, err)
		cert, certPriv, err := generateCert(priv, time.Time{}, time.Time{}.Add(time.Hour*24*14))
		require.NoError(t, err)

		keyBytes, err := x509.MarshalECPrivateKey(certPriv)
		require.NoError(t, err)

		cert2, certPriv2, err := generateCert(priv, time.Time{}, time.Time{}.Add(time.Hour*24*14))
		require.NoError(t, err)

		require.Equal(t, cert2.Signature, cert.Signature)
		require.Equal(t, cert2.Raw, cert.Raw)
		keyBytes2, err := x509.MarshalECPrivateKey(certPriv2)
		require.NoError(t, err)
		require.Equal(t, keyBytes, keyBytes2)
	}
}
