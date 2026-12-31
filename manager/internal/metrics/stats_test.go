package metrics

import (
	"testing"
	"time"
)

func TestStatsCountingAndLatency(t *testing.T) {
	s := New()
	s.RecordSelection("ok", "sg-01", "regional_priority", 2*time.Millisecond)
	s.RecordSelection("ok", "sg-01", "regional_priority", 4*time.Millisecond)
	s.RecordSelection("ok", "my-01", "best_effort", 6*time.Millisecond)
	s.RecordSelection("fallback", "", "no_available_node", 8*time.Millisecond)
	s.RecordSelection("fallback", "", "", 10*time.Millisecond)
	s.RecordAPIRequest()
	s.RecordAPIRequest()
	snap := s.Snapshot()
	if snap.Total != 5 || snap.OK != 3 || snap.Fallback != 2 {
		t.Fatalf("counters: %+v", snap)
	}
	if snap.FallbackReasons["no_available_node"] != 1 || snap.FallbackReasons["unknown"] != 1 {
		t.Fatalf("fallback reasons: %+v", snap.FallbackReasons)
	}
	if snap.NodeSelections["sg-01"] != 2 || snap.NodeSelections["my-01"] != 1 {
		t.Fatalf("node selections: %+v", snap.NodeSelections)
	}
	if snap.APIRequests != 2 || snap.LatencyMs.Samples != 5 || snap.LatencyMs.Max != 10 {
		t.Fatalf("api/latency: %+v", snap)
	}
	if snap.LatencyMs.P50 < 2 || snap.LatencyMs.P95 < 6 || snap.LatencyMs.P99 < 8 {
		t.Fatalf("percentiles wrong: %+v", snap.LatencyMs)
	}
	if snap.LatencyMs.Avg != 6 {
		t.Fatalf("avg wrong: %v", snap.LatencyMs.Avg)
	}
	if s.NodeSelectedCount("sg-01") != 2 || s.NodeSelectedCount("nope") != 0 {
		t.Fatal("NodeSelectedCount wrong")
	}
	// Empty snapshot is safe.
	empty := New().Snapshot()
	if empty.Total != 0 || empty.LatencyMs.Samples != 0 {
		t.Fatalf("empty snapshot: %+v", empty)
	}
}

func TestLatencyRingBounded(t *testing.T) {
	s := New()
	for i := 0; i < latencyRingSize+50; i++ {
		s.RecordSelection("ok", "n", "r", time.Duration(i)*time.Microsecond)
	}
	snap := s.Snapshot()
	if snap.LatencyMs.Samples != latencyRingSize || snap.Total != latencyRingSize+50 {
		t.Fatalf("ring bound not enforced: samples=%d total=%d", snap.LatencyMs.Samples, snap.Total)
	}
}
