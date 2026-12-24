package libp2ptls

import (
	"net"
	"sync"

	pool "github.com/libp2p/go-buffer-pool"
)

const (
	maxRecordPlaintext = 16 << 10
	recordBufferSize   = 64 << 10
)

// recordWriter is the connection that crypto/tls writes to. crypto/tls issues
// one write per record; between hold and release, recordWriter collects them
// so that they share a write.
type recordWriter struct {
	net.Conn

	mx  sync.Mutex
	buf []byte // nil when not holding
	// err is the first write error. The records after a failed or partial write
	// can't be decrypted, and crypto/tls doesn't know about errors in release.
	err error
}

func (w *recordWriter) Write(b []byte) (int, error) {
	w.mx.Lock()
	defer w.mx.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	if w.buf == nil {
		n, err := w.Conn.Write(b)
		w.err = err
		return n, err
	}
	if len(w.buf)+len(b) > cap(w.buf) {
		if err := w.flush(); err != nil {
			return 0, err
		}
	}
	if len(b) > cap(w.buf) {
		n, err := w.Conn.Write(b)
		w.err = err
		return n, err
	}
	w.buf = append(w.buf, b...)
	return len(b), nil
}

// flush must be called with mx held.
func (w *recordWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	_, w.err = w.Conn.Write(w.buf)
	w.buf = w.buf[:0]
	return w.err
}

func (w *recordWriter) hold() {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.buf = pool.Get(recordBufferSize)[:0]
}

func (w *recordWriter) release() error {
	w.mx.Lock()
	defer w.mx.Unlock()
	err := w.err
	if err == nil {
		err = w.flush()
	}
	pool.Put(w.buf)
	w.buf = nil
	return err
}
