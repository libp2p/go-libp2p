package rcmgr

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/prometheus/client_golang/prometheus"
)

var registerOnce sync.Once

func TestTraceReporterStartAndClose(t *testing.T) {
	rcmgr, err := NewResourceManager(NewFixedLimiter(DefaultLimits.AutoScale()), WithTraceReporter(StatsTraceReporter{}))
	if err != nil {
		t.Fatal(err)
	}
	defer rcmgr.Close()
}

func TestConsumeEvent(t *testing.T) {
	evt := TraceEvt{
		Type:     TraceBlockAddStreamEvt,
		Name:     "conn-1",
		DeltaOut: 1,
		Time:     time.Now().Format(time.RFC3339Nano),
	}

	registerOnce.Do(func() {
		MustRegisterWith(prometheus.DefaultRegisterer)
	})

	str, err := NewStatsTraceReporter()
	if err != nil {
		t.Fatal(err)
	}

	str.ConsumeEvent(evt)
}

type noopReporter struct{}

func (noopReporter) ConsumeEvent(TraceEvt) {}

// embeddingReporter embeds the stats reporter and can override ConsumeEvent,
// so it must not be treated as the stats reporter.
type embeddingReporter struct{ StatsTraceReporter }

// recordingReporter is a third-party reporter that keeps every event.
type recordingReporter struct{ evts []TraceEvt }

func (r *recordingReporter) ConsumeEvent(e TraceEvt) { r.evts = append(r.evts, e) }

func newManager(tb testing.TB, opts ...Option) network.ResourceManager {
	tb.Helper()
	m, err := NewResourceManager(NewFixedLimiter(InfiniteLimits), opts...)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { m.Close() })
	return m
}

func openStreamScope(tb testing.TB, m network.ResourceManager) {
	tb.Helper()
	s, err := m.OpenStream(peer.ID("A"), network.DirInbound)
	if err != nil {
		tb.Fatal(err)
	}
	if err := s.ReserveMemory(4096, network.ReservationPriorityAlways); err != nil {
		tb.Fatal(err)
	}
	s.ReleaseMemory(4096)
	s.Done()
}

func assertMetadata(tb testing.TB, label string, evts []TraceEvt) {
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

// The metadata is skipped only when the stats reporter is the sole consumer.
func TestNeedEventMetadata(t *testing.T) {
	sr, err := NewStatsTraceReporter()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		opts []Option
		want bool
	}{
		{"default: StatsTraceReporter only", nil, false},
		{"explicit value StatsTraceReporter", []Option{WithTraceReporter(sr)}, false},
		{"type embedding StatsTraceReporter", []Option{WithTraceReporter(embeddingReporter{sr})}, true},
		{"third-party reporter", []Option{WithTraceReporter(noopReporter{})}, true},
		{"trace file", []Option{WithTrace(filepath.Join(t.TempDir(), "t.json"))}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, tc.opts...)
			if got := m.(*resourceManager).trace.needEventMetadata; got != tc.want {
				t.Errorf("needEventMetadata = %v, want %v", got, tc.want)
			}
		})
	}
}

// A third-party reporter must receive Time and Scope whether or not a trace file
// is configured.
func TestThirdPartyReporterReceivesMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts func(dir string, rep TraceReporter) []Option
	}{
		{"no trace file", func(_ string, rep TraceReporter) []Option {
			return []Option{WithTraceReporter(rep)}
		}},
		{"with trace file", func(dir string, rep TraceReporter) []Option {
			return []Option{WithTraceReporter(rep), WithTrace(filepath.Join(dir, "t.json"))}
		}},
		{"trace file declared first", func(dir string, rep TraceReporter) []Option {
			return []Option{WithTrace(filepath.Join(dir, "t.json")), WithTraceReporter(rep)}
		}},
		{"after the stats reporter", func(_ string, rep TraceReporter) []Option {
			return []Option{WithTraceReporter(StatsTraceReporter{}), WithTraceReporter(rep)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := &recordingReporter{}
			m := newManager(t, tc.opts(t.TempDir(), rep)...)
			// The events emitted while the manager is built must carry them too.
			assertMetadata(t, tc.name+" (construction)", rep.evts)
			openStreamScope(t, m)
			assertMetadata(t, tc.name, rep.evts)
		})
	}
}

// The trace file must carry a non-empty Time and a Scope object.
func TestTraceFileCarriesMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.json")
	m := newManager(t, WithTrace(path))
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

// BenchmarkOpenStreamScope reports the cost of one stream scope lifecycle with
// and without an observer of the event metadata, so the effect of skipping it
// is visible in a single run.
func BenchmarkOpenStreamScope(b *testing.B) {
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"metadata skipped", nil},
		{"metadata observed", []Option{WithTraceReporter(noopReporter{})}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := newManager(b, tc.opts...)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s, err := m.OpenStream(peer.ID("A"), network.DirInbound)
				if err != nil {
					b.Fatal(err)
				}
				s.Done()
			}
		})
	}
}
