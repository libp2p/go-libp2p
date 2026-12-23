// These tests use the package from outside, as a third-party trace reporter does.
package rcmgr_test

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
)

const tracePeer = peer.ID("A")

// recordingReporter is a third-party reporter that keeps every event.
type recordingReporter struct{ evts []rcmgr.TraceEvt }

func (r *recordingReporter) ConsumeEvent(e rcmgr.TraceEvt) { r.evts = append(r.evts, e) }

func newManager(tb testing.TB, opts ...rcmgr.Option) network.ResourceManager {
	tb.Helper()
	m, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(rcmgr.InfiniteLimits), opts...)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { m.Close() })
	return m
}

func openStreamScope(tb testing.TB, m network.ResourceManager) {
	tb.Helper()
	s, err := m.OpenStream(tracePeer, network.DirInbound)
	if err != nil {
		tb.Fatal(err)
	}
	if err := s.ReserveMemory(4096, network.ReservationPriorityAlways); err != nil {
		tb.Fatal(err)
	}
	s.ReleaseMemory(4096)
	s.Done()
}

func assertMetadata(tb testing.TB, label string, evts []rcmgr.TraceEvt) {
	tb.Helper()
	if len(evts) == 0 {
		tb.Fatalf("%s: reporter received no events", label)
	}
	var sawNamed bool
	for _, e := range evts {
		if e.Time == "" {
			tb.Errorf("%s: event %q has empty Time", label, e.Type)
		}
		if e.Name != "" {
			sawNamed = true
			if e.Scope == nil {
				tb.Errorf("%s: event %q has Name=%q but nil Scope", label, e.Type, e.Name)
			}
		}
	}
	if !sawNamed {
		tb.Errorf("%s: never saw a named event", label)
	}
}

// A third-party reporter must receive Time and Scope whether or not a trace file
// is configured.
func TestThirdPartyReporterReceivesMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts func(dir string, rep rcmgr.TraceReporter) []rcmgr.Option
	}{
		{"no trace file", func(_ string, rep rcmgr.TraceReporter) []rcmgr.Option {
			return []rcmgr.Option{rcmgr.WithTraceReporter(rep)}
		}},
		{"with trace file", func(dir string, rep rcmgr.TraceReporter) []rcmgr.Option {
			return []rcmgr.Option{rcmgr.WithTraceReporter(rep), rcmgr.WithTrace(filepath.Join(dir, "t.json"))}
		}},
		{"trace file declared first", func(dir string, rep rcmgr.TraceReporter) []rcmgr.Option {
			return []rcmgr.Option{rcmgr.WithTrace(filepath.Join(dir, "t.json")), rcmgr.WithTraceReporter(rep)}
		}},
		{"after the stats reporter", func(_ string, rep rcmgr.TraceReporter) []rcmgr.Option {
			return []rcmgr.Option{rcmgr.WithTraceReporter(rcmgr.StatsTraceReporter{}), rcmgr.WithTraceReporter(rep)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := &recordingReporter{}
			m := newManager(t, tc.opts(t.TempDir(), rep)...)
			// The events emitted while the manager is built must carry it too.
			assertMetadata(t, tc.name+" (construction)", rep.evts)
			openStreamScope(t, m)
			assertMetadata(t, tc.name, rep.evts)
		})
	}
}

// The trace file must still carry a non-empty Time and a Scope object.
func TestTraceFileCarriesMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.json")
	m := newManager(t, rcmgr.WithTrace(path))
	openStreamScope(t, m)
	m.Close() // flushes and closes the writer

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f) // the writer always gzips, whatever the extension
	if err != nil {
		t.Fatalf("trace file is not valid gzip: %v", err)
	}
	defer gz.Close()

	dec := json.NewDecoder(gz)
	var n, withTime, withScope int
	for {
		var raw map[string]any
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decoding trace record %d: %v", n+1, err)
		}
		n++
		if s, _ := raw["Time"].(string); s != "" {
			withTime++
		}
		if _, ok := raw["Scope"]; ok {
			withScope++
		}
	}
	if n == 0 {
		t.Fatal("no events decoded from trace file")
	}
	if withTime != n {
		t.Errorf("only %d/%d trace records carry a non-empty Time", withTime, n)
	}
	if withScope == 0 {
		t.Errorf("no trace record carries a Scope (of %d)", n)
	}
}
