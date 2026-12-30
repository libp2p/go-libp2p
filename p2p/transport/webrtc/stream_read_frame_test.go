package libp2pwebrtc

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/p2p/transport/webrtc/pb"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// A peer may put the length prefix and the protobuf in one data channel message (rust-libp2p does).
func TestReadFrameSentAsOneMessage(t *testing.T) {
	for _, size := range []int{4000, 4200, 8000, 16000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			tr, listening := getTransport(t)
			tr1, _ := getTransport(t)
			ln, err := tr.Listen(ma.StringCast("/ip4/127.0.0.1/udp/0/webrtc-direct"))
			require.NoError(t, err)
			defer ln.Close()

			dialed := make(chan *stream, 1)
			go func() {
				c, err := tr1.Dial(context.Background(), ln.Multiaddr(), listening)
				if err != nil {
					return
				}
				s, err := c.OpenStream(context.Background())
				if err == nil {
					dialed <- s.(*stream)
				}
			}()
			conn, err := ln.Accept()
			require.NoError(t, err)
			defer conn.Close()
			accepted, err := conn.AcceptStream()
			require.NoError(t, err)
			sender := <-dialed

			body, err := proto.Marshal(&pb.Message{Message: make([]byte, size)})
			require.NoError(t, err)
			frame := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
			_, err = sender.dataChannel.Write(frame) // one data channel message
			require.NoError(t, err)

			require.NoError(t, accepted.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, err = io.ReadFull(accepted, make([]byte, size))
			require.NoError(t, err, "a %d byte data channel message", len(frame))
		})
	}
}
