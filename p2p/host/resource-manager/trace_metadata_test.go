package rcmgr

import (
	"path/filepath"
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

const benchPeer = peer.ID("A")

type noopReporter struct{}

func (noopReporter) ConsumeEvent(TraceEvt) {}

// embeddingReporter embeds the stats reporter and can override ConsumeEvent,
// so it must not be treated as the stats reporter.
type embeddingReporter struct{ StatsTraceReporter }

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
			m, err := NewResourceManager(NewFixedLimiter(InfiniteLimits), tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if got := m.(*resourceManager).trace.needEventMetadata; got != tc.want {
				t.Errorf("needEventMetadata = %v, want %v", got, tc.want)
			}
		})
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
			m, err := NewResourceManager(NewFixedLimiter(InfiniteLimits), tc.opts...)
			if err != nil {
				b.Fatal(err)
			}
			defer m.Close()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s, err := m.OpenStream(benchPeer, network.DirInbound)
				if err != nil {
					b.Fatal(err)
				}
				s.Done()
			}
		})
	}
}
