// Package scheduler implements the explainable weighted relay scoring:
//
//	total cost = geography x Wg + health x Wh + node_weight x Wn   (normalized to 0..100, lower is better)
//
// All inputs are derived from the config snapshot and the health snapshot captured once
// per selection call, so a single selection is computed consistently even while node
// states change concurrently.
package scheduler

import (
	"math"
	"sort"
	"strings"

	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/geoip"
	"github.com/rustdesk-relay-manager/manager/internal/health"
)

// Reasons reported in selection results.
const (
	ReasonRegionalPriority = "regional_priority" // best composite score with both locations known
	ReasonBestEffort       = "best_effort"       // best composite score with at least one unknown location
	ReasonDefaultNode      = "default_node"      // both locations unknown and default node is eligible
	ReasonRuleMatch        = "rule_match"        // a force rule matched
	ReasonBackupNode       = "backup_node"       // only backup nodes were eligible
	ReasonNoAvailableNode  = "no_available_node" // nothing eligible -> caller must fall back
)

// NodeStatus is the per-call view of a node (config + runtime health).
type NodeStatus struct {
	ID                   string
	Address              string
	Country              string
	Region               string
	Enabled              bool
	Maintenance          bool
	Backup               bool
	Weight               int
	Priority             int
	Status               health.Status
	LatencyMs            float64
	ConsecutiveSuccesses int
}

// Snapshot is the immutable input of one evaluation.
type Snapshot struct {
	Nodes              []NodeStatus
	RegionalCost       map[string]map[string]int
	Weights            config.Weights
	DefaultNode        string
	DefaultRegionCost  int
	SameCountryCost    int
	SameRegionCost     int
	UnknownCountryCost int
	Rules              []config.Rule
	RecoveryThreshold  int
}

// Request carries the location inputs of one relay selection.
type Request struct {
	SourceCountry string
	TargetCountry string
}

// NodeScore is the full scoring breakdown of one node (exposed by the simulation API).
type NodeScore struct {
	NodeID         string  `json:"node_id"`
	Eligible       bool    `json:"eligible"`
	ExcludedReason string  `json:"excluded_reason,omitempty"`
	SourceCost     int     `json:"source_cost"`
	TargetCost     int     `json:"target_cost"`
	GeoCost        float64 `json:"geo_cost"`
	HealthCost     float64 `json:"health_cost"`
	ConfigCost     float64 `json:"config_cost"`
	Total          float64 `json:"total"`
	Rule           string  `json:"rule,omitempty"`
	Backup         bool    `json:"backup"`
}

// Result is the outcome of an evaluation.
type Result struct {
	Status        string      `json:"status"` // ok | fallback
	NodeID        string      `json:"node_id,omitempty"`
	Relay         string      `json:"relay,omitempty"`
	Reason        string      `json:"reason"`
	SourceCountry string      `json:"source_country,omitempty"`
	TargetCountry string      `json:"target_country,omitempty"`
	Scores        []NodeScore `json:"scores,omitempty"`
}

// Engine is stateless; all inputs come from the Snapshot.
type Engine struct{}

// New creates a scheduler engine.
func New() *Engine { return &Engine{} }

func isUnknownCountry(c string) bool {
	c = strings.ToUpper(strings.TrimSpace(c))
	return c == "" || c == "ZZ"
}

func clampCost(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// RegionCost resolves the regional network cost between a client country and a node,
// using the explicit matrix first, then wildcard row, same-country / same-region defaults,
// then the default cost.
func RegionCost(country string, n NodeStatus, snap Snapshot) int {
	c := strings.ToUpper(strings.TrimSpace(country))
	if isUnknownCountry(c) {
		return clampCost(snap.UnknownCountryCost)
	}
	if row, ok := snap.RegionalCost[c]; ok {
		if v, ok := row[n.ID]; ok {
			return clampCost(v)
		}
	}
	if row, ok := snap.RegionalCost["*"]; ok {
		if v, ok := row[n.ID]; ok {
			return clampCost(v)
		}
	}
	if n.Country != "" && c == strings.ToUpper(n.Country) {
		return clampCost(snap.SameCountryCost)
	}
	nodeContinent := strings.ToUpper(strings.TrimSpace(n.Region))
	if nodeContinent == "" {
		nodeContinent = geoip.Continent(n.Country)
	}
	if nodeContinent != "" && geoip.Continent(c) == nodeContinent {
		return clampCost(snap.SameRegionCost)
	}
	return clampCost(snap.DefaultRegionCost)
}

// CombineGeo turns the two legs' region costs into one conservative value:
// 60% of the worse leg + 40% of the average leg.
func CombineGeo(a, b int) float64 {
	hi := math.Max(float64(a), float64(b))
	avg := (float64(a) + float64(b)) / 2
	return round2(0.6*hi + 0.4*avg)
}

// HealthCost maps health state, latency and stability into 0..100 (lower is better).
func HealthCost(n NodeStatus) float64 {
	var base float64
	switch n.Status {
	case health.StatusOnline:
		base = 0
	case health.StatusDegraded:
		base = 55
	default:
		return 100
	}
	latencyPenalty := math.Min(10, math.Max(0, n.LatencyMs)/20.0) // 200ms -> 10
	stability := 10.0 - 2.0*math.Min(float64(n.ConsecutiveSuccesses), 5.0)
	if stability < 0 {
		stability = 0
	}
	return round2(base + latencyPenalty + stability)
}

// ConfigCost maps administrator weight (0..100, higher preferred) to a cost (0..100).
func ConfigCost(weight int) float64 {
	if weight < 0 {
		weight = 0
	}
	if weight > 100 {
		weight = 100
	}
	return float64(100 - weight)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func excludedReason(n NodeStatus) string {
	if !n.Enabled {
		return "disabled"
	}
	if n.Maintenance {
		return "maintenance"
	}
	switch n.Status {
	case health.StatusOnline, health.StatusDegraded:
		return ""
	case health.StatusOffline:
		return "offline"
	default:
		return "unknown"
	}
}

type candidate struct {
	node        NodeStatus
	score       NodeScore
	isDefault   bool
	ruleMatched string
}

// Evaluate selects a relay node for the request.
func (e *Engine) Evaluate(req Request, snap Snapshot) Result {
	src := strings.ToUpper(strings.TrimSpace(req.SourceCountry))
	tgt := strings.ToUpper(strings.TrimSpace(req.TargetCountry))
	res := Result{
		Status: "fallback", Reason: ReasonNoAvailableNode,
		SourceCountry: src, TargetCountry: tgt,
	}
	wGeo, wHealth, wConf := float64(snap.Weights.Geography), float64(snap.Weights.Health), float64(snap.Weights.NodeWeight)
	wSum := wGeo + wHealth + wConf
	if wSum <= 0 {
		wGeo, wHealth, wConf, wSum = 70, 20, 10, 100
	}

	cands := make([]candidate, 0, len(snap.Nodes))
	for _, n := range snap.Nodes {
		sc := NodeScore{NodeID: n.ID, Backup: n.Backup}
		if reason := excludedReason(n); reason != "" {
			sc.ExcludedReason = reason
			cands = append(cands, candidate{node: n, score: sc, isDefault: n.ID == snap.DefaultNode})
			continue
		}
		sc.Eligible = true
		sc.SourceCost = RegionCost(src, n, snap)
		sc.TargetCost = RegionCost(tgt, n, snap)
		sc.GeoCost = CombineGeo(sc.SourceCost, sc.TargetCost)
		sc.HealthCost = HealthCost(n)
		sc.ConfigCost = ConfigCost(n.Weight)
		sc.Total = round2((sc.GeoCost*wGeo + sc.HealthCost*wHealth + sc.ConfigCost*wConf) / wSum)
		cands = append(cands, candidate{node: n, score: sc, isDefault: n.ID == snap.DefaultNode})
	}

	// Apply "prefer" rules: they may only lower the geography cost of their target node.
	for _, r := range snap.Rules {
		if r.Mode != "prefer" {
			continue
		}
		if !ruleMatches(r, src, tgt) {
			continue
		}
		cost := 0
		if r.Cost != nil {
			cost = clampCost(*r.Cost)
		}
		for i := range cands {
			if cands[i].node.ID == r.NodeID && cands[i].score.Eligible {
				if float64(cost) < cands[i].score.GeoCost {
					cands[i].score.GeoCost = float64(cost)
					cands[i].score.Total = round2((cands[i].score.GeoCost*wGeo + cands[i].score.HealthCost*wHealth + cands[i].score.ConfigCost*wConf) / wSum)
					cands[i].score.Rule = r.Name
					cands[i].ruleMatched = r.Name
				}
			}
		}
	}

	// Force rules: the first matching rule whose node is eligible wins immediately.
	for _, r := range snap.Rules {
		if r.Mode != "force" || !ruleMatches(r, src, tgt) {
			continue
		}
		for i := range cands {
			if cands[i].node.ID == r.NodeID && cands[i].score.Eligible {
				cands[i].score.Rule = r.Name
				res.Status = "ok"
				res.NodeID = cands[i].node.ID
				res.Relay = cands[i].node.Address
				res.Reason = ReasonRuleMatch
				res.Scores = buildScores(cands)
				return res
			}
		}
	}

	// Default strategy: both locations unknown -> prefer the configured default node when eligible.
	bothUnknown := isUnknownCountry(src) && isUnknownCountry(tgt)
	if bothUnknown && snap.DefaultNode != "" {
		for i := range cands {
			if cands[i].node.ID == snap.DefaultNode && cands[i].score.Eligible {
				res.Status = "ok"
				res.NodeID = cands[i].node.ID
				res.Relay = cands[i].node.Address
				res.Reason = ReasonDefaultNode
				res.Scores = buildScores(cands)
				return res
			}
		}
	}

	// Primary tier first, then backup tier.
	best, tier := pickBest(cands, false)
	if best == nil {
		best, tier = pickBest(cands, true)
	}
	if best == nil {
		res.Scores = buildScores(cands)
		return res
	}
	res.Status = "ok"
	res.NodeID = best.node.ID
	res.Relay = best.node.Address
	switch {
	case tier == 2:
		res.Reason = ReasonBackupNode
	case isUnknownCountry(src) || isUnknownCountry(tgt):
		res.Reason = ReasonBestEffort
	default:
		res.Reason = ReasonRegionalPriority
	}
	res.Scores = buildScores(cands)
	return res
}

func ruleMatches(r config.Rule, src, tgt string) bool {
	if r.SourceCountry != "" && r.SourceCountry != "*" && r.SourceCountry != src {
		return false
	}
	if r.TargetCountry != "" && r.TargetCountry != "*" && r.TargetCountry != tgt {
		return false
	}
	return true
}

func better(a, b *candidate) bool {
	const eps = 1e-9
	if math.Abs(a.score.Total-b.score.Total) > eps {
		return a.score.Total < b.score.Total
	}
	if a.isDefault != b.isDefault {
		return a.isDefault
	}
	if a.node.Priority != b.node.Priority {
		return a.node.Priority < b.node.Priority
	}
	if a.node.Weight != b.node.Weight {
		return a.node.Weight > b.node.Weight
	}
	return a.node.ID < b.node.ID
}

func pickBest(cands []candidate, backup bool) (*candidate, int) {
	var best *candidate
	for i := range cands {
		c := &cands[i]
		if !c.score.Eligible || c.node.Backup != backup {
			continue
		}
		if best == nil || better(c, best) {
			best = c
		}
	}
	if best == nil {
		return nil, 0
	}
	if backup {
		return best, 2
	}
	return best, 1
}

func buildScores(cands []candidate) []NodeScore {
	out := make([]NodeScore, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.score)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Eligible != b.Eligible {
			return a.Eligible
		}
		if a.Eligible {
			if a.Total != b.Total {
				return a.Total < b.Total
			}
		}
		return a.NodeID < b.NodeID
	})
	return out
}
