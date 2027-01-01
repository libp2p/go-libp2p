package quicreuse

import (
	"time"

	"github.com/quic-go/quic-go"
)

// defaultInitialConnectionReceiveWindow is quic-go's initial connection receive window when the config leaves it
// zero (protocol.DefaultInitialMaxData: 1.5 × its 512 KiB initial stream window).
const defaultInitialConnectionReceiveWindow = 768 << 10

var quicConfig = &quic.Config{
	MaxIncomingStreams:         256,
	MaxIncomingUniStreams:      5,              // allow some unidirectional streams, in case we speak WebTransport
	MaxStreamReceiveWindow:     10 * (1 << 20), // 10 MB
	MaxConnectionReceiveWindow: 15 * (1 << 20), // 15 MB
	KeepAlivePeriod:            15 * time.Second,
	Versions:                   []quic.Version{quic.Version1},
	// We don't use datagrams (yet), but this is necessary for WebTransport
	EnableDatagrams: true,
	// Required for WebTransport
	EnableStreamResetPartialDelivery: true,
	// Required for WebTransport. The QUIC transport releases the credit on accept.
	RequireStreamCreditRelease: true,
}
