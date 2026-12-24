package libp2ptls

import (
	"crypto/tls"
	"sync"

	ci "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/sec"
)

type conn struct {
	*tls.Conn
	raw     *recordWriter
	writeMx sync.Mutex

	localPeer       peer.ID
	remotePeer      peer.ID
	remotePubKey    ci.PubKey
	connectionState network.ConnectionState
}

var _ sec.SecureConn = &conn{}

func (c *conn) Write(b []byte) (int, error) {
	c.writeMx.Lock()
	defer c.writeMx.Unlock()
	if len(b) <= maxRecordPlaintext {
		return c.Conn.Write(b)
	}
	c.raw.hold()
	n, err := c.Conn.Write(b)
	if rerr := c.raw.release(); err == nil && rerr != nil {
		return 0, rerr
	}
	return n, err
}

func (c *conn) LocalPeer() peer.ID {
	return c.localPeer
}

func (c *conn) RemotePeer() peer.ID {
	return c.remotePeer
}

func (c *conn) RemotePublicKey() ci.PubKey {
	return c.remotePubKey
}

func (c *conn) ConnState() network.ConnectionState {
	return c.connectionState
}
