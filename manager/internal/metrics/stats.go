// Package metrics keeps in-memory scheduling statistics (no persistence by design).
package metrics

import (
	"sort"
	"sync"
	"time"
)

const latencyRingSize = 1024

// LatencySummary summarizes recent selection latency samples in milliseconds.
type LatencySummary struct {
	P50     float64 `json:"p50"`
	P95     float64 `json:"p95"`
	P99     float64 `json:"p99"`
	Avg     float64 `json:"avg"`
	Max     float64 `json:"max"`
	Samples int     `json:"samples"`
}

// Snapshot is a JSON-friendly view of scheduling statistics.
type Snapshot struct {
	Total           uint64            `json:"total"`
	OK              uint64            `json:"ok"`
	Fallback        uint64            `json:"fallback"`
	FallbackReasons map[string]uint64 `json:"fallback_reasons"`
	NodeSelections  map[string]uint64 `json:"node_selections"`
	LatencyMs       LatencySummary    `json:"latency_ms"`
	APIRequests     uint64            `json:"api_requests"`
}

// Stats is a concurrency-safe statistics collector.
type Stats struct {
	mu              sync.Mutex
	started         time.Time
	total           uint64
	ok              uint64
	fallback        uint64
	fallbackReasons map[string]uint64
	nodeSelections  map[string]uint64
	latRing         []float64
	latPos          int
	latCount        int
	apiRequests     uint64
}

// New creates a Stats collector.
func New() *Stats {
	return &Stats{
		started:         time.Now(),
		fallbackReasons: map[string]uint64{},
		nodeSelections:  map[string]uint64{},
		latRing:         make([]float64, latencyRingSize),
	}
}

// Started returns the collector creation time.
func (s *Stats) Started() time.Time { return s.started }

// RecordSelection records one scheduling decision.
func (s *Stats) RecordSelection(status, nodeID, reason string, dur time.Duration) {
	ms := float64(dur.Microseconds()) / 1000.0
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total++
	if status == "ok" {
		s.ok++
		if nodeID != "" {
			s.nodeSelections[nodeID]++
		}
	} else {
		s.fallback++
		key := reason
		if key == "" {
			key = "unknown"
		}
		s.fallbackReasons[key]++
	}
	s.latRing[s.latPos] = ms
	s.latPos = (s.latPos + 1) % latencyRingSize
	if s.latCount < latencyRingSize {
		s.latCount++
	}
}

// RecordAPIRequest counts one admin API request.
func (s *Stats) RecordAPIRequest() {
	s.mu.Lock()
	s.apiRequests++
	s.mu.Unlock()
}

// NodeSelectedCount returns how many times a node was selected since start.
func (s *Stats) NodeSelectedCount(id string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeSelections[id]
}

// Snapshot returns a consistent copy of all statistics.
func (s *Stats) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := Snapshot{
		Total: s.total, OK: s.ok, Fallback: s.fallback,
		FallbackReasons: make(map[string]uint64, len(s.fallbackReasons)),
		NodeSelections:  make(map[string]uint64, len(s.nodeSelections)),
		APIRequests:     s.apiRequests,
	}
	for k, v := range s.fallbackReasons {
		snap.FallbackReasons[k] = v
	}
	for k, v := range s.nodeSelections {
		snap.NodeSelections[k] = v
	}
	if s.latCount > 0 {
		vals := make([]float64, s.latCount)
		copy(vals, s.latRing[:s.latCount])
		sort.Float64s(vals)
		// Window statistics are computed from the ring itself so Avg/Max stay consistent
		// with the percentiles once the ring has wrapped (no full-history drift).
		var sum float64
		for _, v := range vals {
			sum += v
		}
		snap.LatencyMs = LatencySummary{
			P50:     percentile(vals, 0.50),
			P95:     percentile(vals, 0.95),
			P99:     percentile(vals, 0.99),
			Avg:     sum / float64(len(vals)),
			Max:     vals[len(vals)-1],
			Samples: len(vals),
		}
	}
	return snap
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
