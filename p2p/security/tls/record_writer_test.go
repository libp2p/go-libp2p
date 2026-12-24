package libp2ptls

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type countingConn struct {
	net.Conn
	writes atomic.Int32
	fail   atomic.Bool
}

var errWriteFailed = errors.New("write failed")

func (c *countingConn) Write(b []byte) (int, error) {
	if c.fail.Load() {
		return 0, errWriteFailed
	}
	c.writes.Add(1)
	return c.Conn.Write(b)
}

func connectedPair(t *testing.T) (client, server io.ReadWriteCloser, raw *countingConn) {
	t.Helper()
	clientID, clientKey := createPeer(t)
	serverID, serverKey := createPeer(t)
	clientTransport, err := New(ID, clientKey, nil)
	require.NoError(t, err)
	serverTransport, err := New(ID, serverKey, nil)
	require.NoError(t, err)
	c, s := connect(t)
	raw = &countingConn{Conn: c}
	done := make(chan error, 1)
	go func() {
		sconn, err := serverTransport.SecureInbound(context.Background(), s, clientID)
		server = sconn
		done <- err
	}()
	client, err = clientTransport.SecureOutbound(context.Background(), raw, serverID)
	require.NoError(t, err)
	require.NoError(t, <-done)
	t.Cleanup(func() { client.Close(); server.Close() })
	return client, server, raw
}

func TestLargeWritesShareAWrite(t *testing.T) {
	client, server, raw := connectedPair(t)
	for _, size := range []int{1, maxRecordPlaintext, maxRecordPlaintext + 1, 64<<10 - 4*22, 64 << 10, 1 << 20} {
		// Go past the point where crypto/tls stops using small records.
		for range 3 {
			data := make([]byte, size)
			rand.Read(data)
			before := raw.writes.Load()
			errc := make(chan error, 1)
			go func() {
				_, err := client.Write(data)
				errc <- err
			}()
			got := make([]byte, size)
			_, err := io.ReadFull(server, got)
			require.NoError(t, err)
			require.NoError(t, <-errc)
			require.True(t, bytes.Equal(data, got))
			if size > maxRecordPlaintext {
				require.LessOrEqual(t, int(raw.writes.Load()-before), size/(recordBufferSize-maxRecordPlaintext)+1)
			}
		}
	}
}

func TestConcurrentLargeAndSmallWrites(t *testing.T) {
	client, server, _ := connectedPair(t)
	const perWriter = 50
	sizes := []int{10, maxRecordPlaintext + 1, 100_000}
	var wg sync.WaitGroup
	total := 0
	for i, size := range sizes {
		total += perWriter * size
		wg.Go(func() {
			b := bytes.Repeat([]byte{byte(i)}, size)
			for range perWriter {
				if _, err := client.Write(b); err != nil {
					t.Error(err)
				}
			}
		})
	}
	got := make([]byte, total)
	_, err := io.ReadFull(server, got)
	require.NoError(t, err)
	wg.Wait()
	for i, size := range sizes {
		require.Equal(t, perWriter*size, bytes.Count(got, []byte{byte(i)}))
	}
}

func TestLargeWriteReportsErrors(t *testing.T) {
	client, _, raw := connectedPair(t)
	raw.fail.Store(true)
	_, err := client.Write(make([]byte, 40_000))
	require.ErrorIs(t, err, errWriteFailed)
	// The peer can't decrypt anything that follows, so the error must stick.
	raw.fail.Store(false)
	_, err = client.Write([]byte("foobar"))
	require.ErrorIs(t, err, errWriteFailed)
}
