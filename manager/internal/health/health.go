// Package health probes relay nodes (DNS resolution + TCP connect to the relay port)
// and maintains debounced node health states.
//
// TCP reachability only proves the relay port accepts connections from the probe point;
// it does NOT prove relay protocol, key authentication or client connectivity. UI and
// logs must present it as such.
package health

import (
	"math"
	"net/netip"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/config"
)

// Status is the health state of a relay node.
type Status string

const (
	StatusUnknown  Status = "unknown"
	StatusOnline   Status = "online"
	StatusDegraded Status = "degraded"
	StatusOffline  Status = "offline"
)

// State is the health record of one node.
type State struct {
	Status               Status    `json:"status"`
	LatencyMs            float64   `json:"latency_ms"`
	LastCheck            time.Time `json:"last_check"`
	LastOnline           time.Time `json:"last_online"`
	LastChange           time.Time `json:"last_change"`
	ConsecutiveFailures  int       `json:"consecutive_failures"`
	ConsecutiveSuccesses int       `json:"consecutive_successes"`
	LastError            string    `json:"last_error,omitempty"`
	TotalChecks          uint64    `json:"total_checks"`
	TotalFailures        uint64    `json:"total_failures"`
}

// Result is the outcome of a single probe.
type Result struct {
	OK        bool
	LatencyMs float64
	Error     string
	DNSOK     bool
}

// Params are the runtime health-check parameters derived from config.
type Params struct {
	Timeout               time.Duration
	FailureThreshold      int
	RecoveryThreshold     int
	DegradedAfterFailures int
	DegradedLatency       time.Duration
	MaxConcurrency        int
	AllowLinkLocal        bool
	DenyCIDRs             []netip.Prefix
}

// ParamsFromConfig converts the YAML health section into probe parameters.
func ParamsFromConfig(h config.HealthConfig) Params {
	p := Params{
		Timeout:               time.Duration(h.TimeoutMs) * time.Millisecond,
		FailureThreshold:      h.FailureThreshold,
		RecoveryThreshold:     h.RecoveryThreshold,
		DegradedAfterFailures: h.DegradedAfterFailures,
		DegradedLatency:       time.Duration(h.DegradedLatencyMs) * time.Millisecond,
		MaxConcurrency:        h.MaxConcurrency,
		AllowLinkLocal:        h.AllowLinkLocal,
	}
	if p.Timeout <= 0 {
		p.Timeout = 2 * time.Second
	}
	if p.FailureThreshold < 1 {
		p.FailureThreshold = 3
	}
	if p.RecoveryThreshold < 1 {
		p.RecoveryThreshold = 2
	}
	if p.DegradedAfterFailures < 1 {
		p.DegradedAfterFailures = 1
	}
	if p.MaxConcurrency < 1 {
		p.MaxConcurrency = 16
	}
	for _, s := range h.DenyCIDRs {
		if pfx, err := netip.ParsePrefix(s); err == nil {
			p.DenyCIDRs = append(p.DenyCIDRs, pfx)
		}
	}
	return p
}

func (s *State) setStatus(next Status, now time.Time) {
	if s.Status != next {
		s.Status = next
		s.LastChange = now
	}
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// Transition applies one probe result to a state using the debounced state machine:
//
//	Unknown  --ok-->                         Online
//	Unknown  --fail x failure_threshold-->   Offline  (in between: Degraded after degraded_after_failures)
//	Online   --fail x degraded_after_failures (and < threshold)--> Degraded
//	Online   --fail x failure_threshold-->   Offline
//	Online   --ok but latency > degraded_latency--> Degraded
//	Degraded --ok x recovery_threshold-->    Online
//	Degraded --fail x failure_threshold-->   Offline
//	Offline  --ok x recovery_threshold-->    Online
func Transition(prev State, res Result, p Params, now time.Time) State {
	s := prev
	if s.Status == "" {
		s.Status = StatusUnknown
	}
	s.LastCheck = now
	s.TotalChecks++
	if res.OK {
		s.ConsecutiveSuccesses++
		s.ConsecutiveFailures = 0
		s.LatencyMs = round2(res.LatencyMs)
		s.LastError = ""
		s.LastOnline = now
		switch s.Status {
		case StatusUnknown:
			s.setStatus(StatusOnline, now)
		case StatusOffline, StatusDegraded:
			if s.ConsecutiveSuccesses >= p.RecoveryThreshold {
				s.setStatus(StatusOnline, now)
			}
		case StatusOnline:
			if p.DegradedLatency > 0 && res.LatencyMs > float64(p.DegradedLatency.Milliseconds()) {
				s.setStatus(StatusDegraded, now)
			}
		}
		return s
	}
	s.TotalFailures++
	s.ConsecutiveFailures++
	s.ConsecutiveSuccesses = 0
	s.LatencyMs = 0
	s.LastError = res.Error
	switch s.Status {
	case StatusUnknown, StatusOnline, StatusDegraded:
		if s.ConsecutiveFailures >= p.FailureThreshold {
			s.setStatus(StatusOffline, now)
		} else if s.ConsecutiveFailures >= p.DegradedAfterFailures && s.Status != StatusDegraded {
			s.setStatus(StatusDegraded, now)
		}
	}
	return s
}

// EffectiveStatus overlays the node's administrative flags on its health status.
// The returned value uses the public status vocabulary: online, degraded, offline,
// disabled, maintenance, unknown.
func EffectiveStatus(enabled, maintenance bool, hs Status) string {
	if !enabled {
		return "disabled"
	}
	if maintenance {
		return "maintenance"
	}
	switch hs {
	case StatusOnline:
		return "online"
	case StatusDegraded:
		return "degraded"
	case StatusOffline:
		return "offline"
	default:
		return "unknown"
	}
}
