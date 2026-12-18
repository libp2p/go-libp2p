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
	"fmt"
	"io"
	"math/big"
	mrand "math/rand"
	"net"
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

	t.Run("accepting the leaf when extra certificates are appended", func(t *testing.T) {
		leaf := generateCertWithKey(t, ecdsaKey, now, now.Add(14*24*time.Hour))
		// An RSA cert is appended. If the check looked at anything other than the
		// leaf it would reject this; pinning the leaf must still succeed.
		appended := generateCertWithKey(t, rsaKey, now, now.Add(14*24*time.Hour))
		require.NoError(t, verifyRawCerts([][]byte{leaf.Raw, appended.Raw}, []multihash.DecodedMultihash{sha256Multihash(t, leaf.Raw)}))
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

	pinnedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pinnedCert := generateCertWithKey(t, pinnedKey, now, now.Add(14*24*time.Hour))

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
		{
			// The certhash must pin the leaf (rawCerts[0]), whose key signs the
			// handshake, not some other certificate appended to the chain.
			name:   "certhash only matches a non-leaf certificate in the chain",
			certs:  [][]byte{generateCertWithKey(t, ecdsaKey, now, now.Add(time.Hour)).Raw, pinnedCert.Raw},
			hashes: []multihash.DecodedMultihash{sha256Multihash(t, pinnedCert.Raw)},
			errStr: "cert hash not found",
		},
		{
			name:   "certhash matches a non-leaf certificate in a longer chain",
			certs:  [][]byte{generateCertWithKey(t, ecdsaKey, now, now.Add(time.Hour)).Raw, generateCertWithKey(t, ecdsaKey, now, now.Add(time.Hour)).Raw, pinnedCert.Raw},
			hashes: []multihash.DecodedMultihash{sha256Multihash(t, pinnedCert.Raw)},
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

// An RSA key is rejected whichever way the certificate is signed.
func TestCertificateVerificationRejectsRSAPSS(t *testing.T) {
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
	require.ErrorContains(t, err, "cert uses RSA")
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

// A session cache set with WithTLSClientConfig must not let a dial resume an
// earlier session and skip the certhash check. go-libp2p listeners don't issue
// session tickets, so the server here is a plain QUIC server that does.
func TestCertHashCheckedWithSessionCache(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := generateCertWithKey(t, key, time.Now(), time.Now().Add(13*24*time.Hour))
	// The client only gets as far as waiting for HTTP/3 settings if the server
	// offers these QUIC features.
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}},
		NextProtos:   []string{http3.NextProtoH3},
	}, &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true, RequireStreamCreditRelease: true})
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
	serverID, err := peer.IDFromPrivateKey(clientKey) // these dials never reach the peer ID check
	require.NoError(t, err)
	cm, err := quicreuse.NewConnManager(quic.StatelessResetKey{}, quic.TokenGeneratorKey{})
	require.NoError(t, err)
	defer cm.Close()
	tr, err := New(clientKey, nil, cm, nil, &network.NullResourceManager{},
		WithTLSClientConfig(&tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(1)}))
	require.NoError(t, err)
	defer tr.(io.Closer).Close()

	addr := ma.StringCast(fmt.Sprintf("/ip4/127.0.0.1/udp/%d/quic-v1/webtransport", ln.Addr().(*net.UDPAddr).Port))
	dial := func(pinned []byte) error {
		hash := sha256.Sum256(pinned)
		certhash, err := addrComponentForCert(hash[:])
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err = tr.Dial(ctx, addr.Encapsulate(certhash), serverID)
		return err
	}

	// The first dial pins the server's certificate, so the TLS handshake
	// succeeds and the server issues a session ticket. The dial then times out
	// waiting for HTTP/3 settings, as the server doesn't speak HTTP/3.
	require.ErrorIs(t, dial(cert.Raw), context.DeadlineExceeded)
	// A dial that pins another certificate must fail the certhash check.
	var mismatch ErrCertHashMismatch
	require.ErrorAs(t, dial([]byte("foobar")), &mismatch)
}
