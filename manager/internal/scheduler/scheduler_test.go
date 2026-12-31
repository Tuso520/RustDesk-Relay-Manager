package scheduler

import (
	"math"
	"testing"

	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/health"
)

func node(id, country string, status health.Status) NodeStatus {
	return NodeStatus{
		ID: id, Address: id + ".example:21117", Country: country, Region: "AS",
		Enabled: true, Weight: 100, Priority: 10, Status: status, LatencyMs: 1.0, ConsecutiveSuccesses: 5,
	}
}

func baseSnapshot() Snapshot {
	return Snapshot{
		Nodes: []NodeStatus{
			node("sg-01", "SG", health.StatusOnline),
			node("my-01", "MY", health.StatusOnline),
		},
		RegionalCost: map[string]map[string]int{
			"SG": {"sg-01": 5, "my-01": 15},
			"MY": {"sg-01": 15, "my-01": 5},
			"TH": {"sg-01": 25, "my-01": 20},
			"VN": {"sg-01": 25, "my-01": 35},
			"ID": {"sg-01": 20, "my-01": 25},
		},
		Weights:            config.Weights{Geography: 70, Health: 20, NodeWeight: 10},
		DefaultNode:        "sg-01",
		DefaultRegionCost:  50,
		SameCountryCost:    5,
		SameRegionCost:     25,
		UnknownCountryCost: 50,
		RecoveryThreshold:  2,
	}
}

func scoreOf(t *testing.T, res Result, id string) NodeScore {
	t.Helper()
	for _, s := range res.Scores {
		if s.NodeID == id {
			return s
		}
	}
	t.Fatalf("score for %s not found", id)
	return NodeScore{}
}

func TestSpecScenarios(t *testing.T) {
	e := New()
	snap := baseSnapshot()
	cases := []struct {
		name, src, tgt, wantNode, wantReason string
	}{
		{"TH->VN prefers SG", "TH", "VN", "sg-01", ReasonRegionalPriority},
		{"MY->MY prefers MY", "MY", "MY", "my-01", ReasonRegionalPriority},
		{"SG->SG prefers SG", "SG", "SG", "sg-01", ReasonRegionalPriority},
		{"TH->TH prefers MY", "TH", "TH", "my-01", ReasonRegionalPriority},
		{"ID->VN: sg(20,25)=22.5 vs my(25,35)=31 -> SG", "ID", "VN", "sg-01", ReasonRegionalPriority},
		{"unknown both -> default node", "", "", "sg-01", ReasonDefaultNode},
		{"unknown both default node ignored? -> default node", "ZZ", "ZZ", "sg-01", ReasonDefaultNode},
	}
	for _, tc := range cases {
		res := e.Evaluate(Request{SourceCountry: tc.src, TargetCountry: tc.tgt}, snap)
		if res.Status != "ok" || res.NodeID != tc.wantNode || res.Reason != tc.wantReason {
			t.Errorf("%s: got status=%s node=%s reason=%s, want node=%s reason=%s", tc.name, res.Status, res.NodeID, res.Reason, tc.wantNode, tc.wantReason)
		}
	}
	// Symmetry: swapping source/target never changes the outcome.
	for _, pair := range [][2]string{{"TH", "VN"}, {"MY", "ID"}, {"SG", "US"}, {"", "TH"}, {"VN", "ZZ"}} {
		a := e.Evaluate(Request{SourceCountry: pair[0], TargetCountry: pair[1]}, snap)
		b := e.Evaluate(Request{SourceCountry: pair[1], TargetCountry: pair[0]}, snap)
		if a.NodeID != b.NodeID || a.Status != b.Status || a.Reason != b.Reason {
			t.Errorf("order dependence for %v: %+v vs %+v", pair, a, b)
		}
	}
}

func TestUSvsSEACompositeCost(t *testing.T) {
	e := New()
	snap := baseSnapshot()
	// US has no explicit row: same continent? no -> default 50 for both; add wildcard row for US preference.
	snap.RegionalCost["*"] = map[string]int{"sg-01": 60, "my-01": 45}
	res := e.Evaluate(Request{SourceCountry: "US", TargetCountry: "TH"}, snap)
	// SG: src 60, tgt 25 -> 0.6*60+0.4*42.5 = 53.0; MY: src 45, tgt 20 -> 0.6*45+0.4*32.5 = 40.0 -> MY wins.
	if res.NodeID != "my-01" {
		t.Fatalf("US->TH want my-01, got %s (%+v)", res.NodeID, res.Scores)
	}
	s := scoreOf(t, res, "my-01")
	if math.Abs(s.GeoCost-40.0) > 0.001 || s.SourceCost != 45 || s.TargetCost != 20 {
		t.Fatalf("unexpected geo score: %+v", s)
	}
	// Remove the wildcard row: US falls back to default_region_cost 50 for both nodes.
	// MY: src 50, tgt 20 -> 0.6*50 + 0.4*35 = 44.0; SG: src 50, tgt 25 -> 30 + 15 = 45.0 -> MY wins.
	delete(snap.RegionalCost, "*")
	res = e.Evaluate(Request{SourceCountry: "US", TargetCountry: "TH"}, snap)
	if res.NodeID != "my-01" {
		t.Fatalf("US->TH without wildcard want my-01, got %s", res.NodeID)
	}
	if s := scoreOf(t, res, "my-01"); s.SourceCost != 50 || s.TargetCost != 20 || s.GeoCost != 44.0 {
		t.Fatalf("default fallback costs wrong: %+v", s)
	}
}

func TestEligibilityAndDegraded(t *testing.T) {
	e := New()
	snap := baseSnapshot()
	// Offline SG -> MY selected regardless of scores.
	snap.Nodes[0].Status = health.StatusOffline
	res := e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.Status != "ok" || res.NodeID != "my-01" {
		t.Fatalf("offline should be excluded: %+v", res)
	}
	if s := scoreOf(t, res, "sg-01"); s.Eligible || s.ExcludedReason != "offline" {
		t.Fatalf("sg-01 should be marked offline: %+v", s)
	}
	// Disabled / maintenance / unknown exclusions.
	snap = baseSnapshot()
	snap.Nodes[0].Status = health.StatusOnline
	snap.Nodes[0].Enabled = false
	res = e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.NodeID != "my-01" || scoreOf(t, res, "sg-01").ExcludedReason != "disabled" {
		t.Fatalf("disabled not excluded: %+v", res)
	}
	snap = baseSnapshot()
	snap.Nodes[0].Maintenance = true
	res = e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.NodeID != "my-01" || scoreOf(t, res, "sg-01").ExcludedReason != "maintenance" {
		t.Fatalf("maintenance not excluded: %+v", res)
	}
	snap = baseSnapshot()
	snap.Nodes[0].Status = health.StatusUnknown
	res = e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.NodeID != "my-01" || scoreOf(t, res, "sg-01").ExcludedReason != "unknown" {
		t.Fatalf("unknown not excluded: %+v", res)
	}
	// Degraded node is still eligible but deprioritized: MY degraded (base 55), SG online.
	snap = baseSnapshot()
	snap.Nodes[1].Status = health.StatusDegraded
	snap.Nodes[1].ConsecutiveSuccesses = 0
	res = e.Evaluate(Request{SourceCountry: "MY", TargetCountry: "MY"}, snap)
	// MY geo 5 vs SG geo 15: MY total = 5*.7 + health(55+10)*.2 = 3.5+13=16.5+0=16.5; SG = 15*.7 + 0 = 10.5 -> SG wins.
	if res.NodeID != "sg-01" {
		t.Fatalf("degraded node should lose to healthy when geo advantage is small: %+v", res.Scores)
	}
	// All unavailable -> fallback.
	snap = baseSnapshot()
	for i := range snap.Nodes {
		snap.Nodes[i].Status = health.StatusOffline
	}
	res = e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.Status != "fallback" || res.Reason != ReasonNoAvailableNode || res.NodeID != "" {
		t.Fatalf("all offline want fallback: %+v", res)
	}
	// Empty node list -> fallback.
	res = e.Evaluate(Request{}, Snapshot{})
	if res.Status != "fallback" {
		t.Fatalf("empty snapshot want fallback: %+v", res)
	}
}

func TestWeightsAndNodeWeightChange(t *testing.T) {
	e := New()
	// Default: MY->MY picks my-01 (geo 5 vs 15 -> 3.5 vs 10.5).
	snap := baseSnapshot()
	if res := e.Evaluate(Request{SourceCountry: "MY", TargetCountry: "MY"}, snap); res.NodeID != "my-01" {
		t.Fatalf("baseline MY->MY want my-01, got %s", res.NodeID)
	}
	// Make node_weight dominate: sg-01 weight 100 (cost 0), my-01 weight 0 (cost 100).
	snap.Nodes[0].Weight = 100
	snap.Nodes[1].Weight = 0
	snap.Weights = config.Weights{Geography: 10, Health: 0, NodeWeight: 90}
	res := e.Evaluate(Request{SourceCountry: "MY", TargetCountry: "MY"}, snap)
	// my-01: 5*.1 + 100*.9 = 90.5; sg-01: 15*.1 + 0 = 1.5 -> sg-01.
	if res.NodeID != "sg-01" {
		t.Fatalf("node weight change should flip result: %+v", res.Scores)
	}
	// Zero-node_weight snapshot with only geography weight behaves as pure geo.
	snap.Weights = config.Weights{Geography: 100}
	res = e.Evaluate(Request{SourceCountry: "MY", TargetCountry: "MY"}, snap)
	if res.NodeID != "my-01" {
		t.Fatalf("pure geography weight: got %s", res.NodeID)
	}
	// Zero total weights falls back to built-in defaults without panicking.
	snap.Weights = config.Weights{}
	if res := e.Evaluate(Request{SourceCountry: "MY", TargetCountry: "MY"}, snap); res.Status != "ok" {
		t.Fatalf("zero weights: %+v", res)
	}
}

func TestTieBreakingIsStable(t *testing.T) {
	e := New()
	mk := func() Snapshot {
		return Snapshot{
			Nodes: []NodeStatus{
				{ID: "b-node", Address: "b:1", Country: "SG", Enabled: true, Weight: 100, Priority: 10, Status: health.StatusOnline, ConsecutiveSuccesses: 5},
				{ID: "a-node", Address: "a:1", Country: "SG", Enabled: true, Weight: 100, Priority: 10, Status: health.StatusOnline, ConsecutiveSuccesses: 5},
			},
			Weights:           config.Weights{Geography: 70, Health: 20, NodeWeight: 10},
			DefaultRegionCost: 50, SameCountryCost: 5, SameRegionCost: 25, UnknownCountryCost: 50,
		}
	}
	// Same country, identical everything -> lexicographically smaller ID wins.
	if res := e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, mk()); res.NodeID != "a-node" {
		t.Fatalf("tie-break by id: got %s", res.NodeID)
	}
	// Priority beats ID.
	snap := mk()
	snap.Nodes[0].Priority = 1
	if res := e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap); res.NodeID != "b-node" {
		t.Fatalf("tie-break by priority: got %s", res.NodeID)
	}
	// Default node beats priority on exact tie.
	snap = mk()
	snap.Nodes[0].Priority = 1
	snap.DefaultNode = "a-node"
	if res := e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap); res.NodeID != "a-node" {
		t.Fatalf("default node should win exact tie: got %s", res.NodeID)
	}
}

func TestRulesForceAndPrefer(t *testing.T) {
	e := New()
	snap := baseSnapshot()
	cost := 1
	snap.Rules = []config.Rule{
		{Name: "prefer-my", SourceCountry: "TH", TargetCountry: "VN", NodeID: "my-01", Mode: "prefer", Cost: &cost},
	}
	// Without prefer: TH->VN picks sg-01 (25 vs 32). With prefer my geo=1 -> my wins.
	res := e.Evaluate(Request{SourceCountry: "TH", TargetCountry: "VN"}, snap)
	if res.NodeID != "my-01" || scoreOf(t, res, "my-01").Rule != "prefer-my" {
		t.Fatalf("prefer rule not applied: %+v", res)
	}
	// Rule must not match other country pairs.
	if res := e.Evaluate(Request{SourceCountry: "TH", TargetCountry: "TH"}, snap); res.NodeID != "my-01" || scoreOf(t, res, "my-01").Rule != "" {
		// TH->TH naturally prefers my-01 (20 vs 25); rule must be empty.
		if scoreOf(t, res, "my-01").Rule != "" {
			t.Fatalf("prefer rule leaked to unrelated pair: %+v", res)
		}
	}
	// Force rule: overrides scoring and has priority in rule order.
	snap.Rules = []config.Rule{
		{Name: "force-my", SourceCountry: "SG", TargetCountry: "*", NodeID: "my-01", Mode: "force"},
		{Name: "force-sg", SourceCountry: "*", TargetCountry: "*", NodeID: "sg-01", Mode: "force"},
	}
	res = e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.NodeID != "my-01" || res.Reason != ReasonRuleMatch {
		t.Fatalf("force rule order: %+v", res)
	}
	// Force rule pointing at an offline node is skipped, later rule applies.
	snap.Nodes[1].Status = health.StatusOffline
	res = e.Evaluate(Request{SourceCountry: "SG", TargetCountry: "SG"}, snap)
	if res.NodeID != "sg-01" || res.Reason != ReasonRuleMatch {
		t.Fatalf("force rule with offline node should fall through: %+v", res)
	}
	// Wildcard rule matches any pair.
	res = e.Evaluate(Request{SourceCountry: "JP", TargetCountry: "US"}, snap)
	if res.NodeID != "sg-01" || res.Reason != ReasonRuleMatch {
		t.Fatalf("wildcard force rule: %+v", res)
	}
}

func TestBackupTier(t *testing.T) {
	e := New()
	snap := baseSnapshot()
	snap.Nodes[0].Backup = true
	snap.Nodes[1].Backup = true
	// Only backup nodes -> usable, reason backup_node.
	res := e.Evaluate(Request{SourceCountry: "TH", TargetCountry: "VN"}, snap)
	if res.Status != "ok" || res.Reason != ReasonBackupNode || res.NodeID != "sg-01" {
		t.Fatalf("backup tier: %+v", res)
	}
	// Primary node added -> primary always beats a better-scoring backup.
	snap.Nodes = append(snap.Nodes, node("id-01", "ID", health.StatusOnline))
	snap.Nodes[2].Backup = false
	snap.RegionalCost["TH"]["id-01"] = 99
	snap.RegionalCost["VN"]["id-01"] = 99
	res = e.Evaluate(Request{SourceCountry: "TH", TargetCountry: "VN"}, snap)
	if res.NodeID != "id-01" || res.Reason != ReasonRegionalPriority {
		t.Fatalf("primary tier should be preferred over backup: %+v", res)
	}
	// Backup chosen with reason backup_node even when geo known.
	snap2 := baseSnapshot()
	snap2.Nodes[0].Backup = true // my-01 becomes primary, sg-01 backup
	res = e.Evaluate(Request{SourceCountry: "TH", TargetCountry: "VN"}, snap2)
	if res.NodeID != "my-01" {
		t.Fatalf("primary my-01 expected: %+v", res)
	}
}

func TestRegionCostFallbacks(t *testing.T) {
	snap := baseSnapshot()
	n := snap.Nodes[0] // sg-01 SG/AS
	if got := RegionCost("SG", n, snap); got != 5 {
		t.Errorf("matrix SG->sg-01 = %d want 5", got)
	}
	if got := RegionCost("th", n, snap); got != 25 { // lowercase normalized
		t.Errorf("matrix th->sg-01 = %d want 25", got)
	}
	// Country without matrix row but same continent (JP -> AS): same region cost.
	if got := RegionCost("JP", n, snap); got != snap.SameRegionCost {
		t.Errorf("same-continent default = %d want %d", got, snap.SameRegionCost)
	}
	// Country in another continent with no matrix row: default cost.
	if got := RegionCost("US", n, snap); got != snap.DefaultRegionCost {
		t.Errorf("default region cost = %d want %d", got, snap.DefaultRegionCost)
	}
	// Same country wins over same region when no matrix entry.
	n2 := NodeStatus{ID: "jp-01", Country: "JP", Region: ""}
	if got := RegionCost("JP", n2, snap); got != snap.SameCountryCost {
		t.Errorf("same country default = %d want %d", got, snap.SameCountryCost)
	}
	// Node without region derives continent from country.
	n3 := NodeStatus{ID: "kr-01", Country: "KR", Region: ""}
	if got := RegionCost("JP", n3, snap); got != snap.SameRegionCost {
		t.Errorf("derived continent default = %d want %d", got, snap.SameRegionCost)
	}
	// Unknown country -> unknown country cost.
	if got := RegionCost("", n, snap); got != snap.UnknownCountryCost {
		t.Errorf("unknown country cost = %d want %d", got, snap.UnknownCountryCost)
	}
	if got := RegionCost("ZZ", n, snap); got != snap.UnknownCountryCost {
		t.Errorf("ZZ cost = %d want %d", got, snap.UnknownCountryCost)
	}
	// Unknown country on one side -> best_effort reason.
	e := New()
	res := e.Evaluate(Request{SourceCountry: "TH", TargetCountry: ""}, snap)
	if res.Status != "ok" || res.Reason != ReasonBestEffort {
		t.Fatalf("one unknown side want best_effort: %+v", res)
	}
	// Values outside 0..100 are clamped.
	snap.RegionalCost["TH"]["sg-01"] = 500
	if got := RegionCost("TH", n, snap); got != 100 {
		t.Errorf("clamp high: %d", got)
	}
	snap.RegionalCost["TH"]["sg-01"] = -5
	if got := RegionCost("TH", n, snap); got != 0 {
		t.Errorf("clamp low: %d", got)
	}
}

func TestHealthCostFormula(t *testing.T) {
	n := NodeStatus{Status: health.StatusOnline, LatencyMs: 0, ConsecutiveSuccesses: 5}
	if got := HealthCost(n); got != 0 {
		t.Errorf("stable online zero-latency cost = %v want 0", got)
	}
	n.LatencyMs = 100 // 5 penalty
	if got := HealthCost(n); got != 5 {
		t.Errorf("latency penalty = %v want 5", got)
	}
	n.LatencyMs = 5000 // capped at 10
	if got := HealthCost(n); got != 10 {
		t.Errorf("latency penalty cap = %v want 10", got)
	}
	n = NodeStatus{Status: health.StatusOnline, LatencyMs: 0, ConsecutiveSuccesses: 0} // stability 10
	if got := HealthCost(n); got != 10 {
		t.Errorf("fresh online stability = %v want 10", got)
	}
	n = NodeStatus{Status: health.StatusDegraded, LatencyMs: 0, ConsecutiveSuccesses: 0}
	if got := HealthCost(n); got != 65 {
		t.Errorf("degraded unstable cost = %v want 65", got)
	}
	n = NodeStatus{Status: health.StatusOffline}
	if got := HealthCost(n); got != 100 {
		t.Errorf("offline cost = %v want 100", got)
	}
	if got := ConfigCost(100); got != 0 {
		t.Errorf("ConfigCost(100)=%v", got)
	}
	if got := ConfigCost(0); got != 100 {
		t.Errorf("ConfigCost(0)=%v", got)
	}
	if got := ConfigCost(250); got != 0 {
		t.Errorf("ConfigCost clamps high=%v", got)
	}
	if got := CombineGeo(20, 40); got != 0.6*40+0.4*30 {
		t.Errorf("CombineGeo=%v", got)
	}
}
