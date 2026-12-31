package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/app"
	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
	"github.com/rustdesk-relay-manager/manager/internal/node"
	"github.com/rustdesk-relay-manager/manager/internal/version"
)

// Health endpoints -----------------------------------------------------------------

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": "relay-manager", "api_version": version.APIVersion})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	cfg := s.app.Store().Current()
	ready := s.app.Store().Revision() != ""
	status := http.StatusOK
	state := "ready"
	if !ready {
		status = http.StatusServiceUnavailable
		state = "starting"
	}
	writeJSON(w, status, map[string]any{"status": state, "geoip_available": s.app.GeoIPStatus().Available, "nodes": len(cfg.Nodes)})
}

// Status / version / logs / geoip ------------------------------------------------

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.app.Status())
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.app.Versions())
}

var componentRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be within 1-500")
			return
		}
		limit = n
	}
	minLevel := logging.LevelDebug
	if v := q.Get("level"); v != "" {
		lv, err := logging.ParseLevel(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid level (want debug|info|warn|error)")
			return
		}
		minLevel = lv
	}
	component := q.Get("component")
	if component != "" && !componentRe.MatchString(component) {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid component filter")
		return
	}
	var since time.Time
	if v := q.Get("since"); v != "" {
		if ts, err := time.Parse(time.RFC3339, v); err == nil {
			since = ts
		} else if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
			since = time.Unix(sec, 0)
		} else {
			writeError(w, http.StatusBadRequest, "invalid_request", "since must be RFC3339 or unix seconds")
			return
		}
	}
	entries := s.log.QueryLogs(limit, minLevel, component, since)
	if entries == nil {
		entries = []logging.Entry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "count": len(entries)})
}

func (s *Server) handleGeoIPStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.app.GeoIPStatus())
}

func (s *Server) handleGeoIPUpdate(w http.ResponseWriter, r *http.Request) {
	cfg := s.app.Store().Current()
	timeout := time.Duration(cfg.GeoIP.UpdateTimeoutSeconds+5) * time.Second
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if err := s.app.UpdateGeoIP(ctx); err != nil {
		s.log.Warn("geoip", "manual GeoIP update failed", "error", err.Error())
		writeError(w, http.StatusBadGateway, "geoip_update_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.app.GeoIPStatus()})
}

// Nodes ----------------------------------------------------------------------------

type nodeInput struct {
	ID          *string `json:"id"`
	Name        *string `json:"name"`
	Address     *string `json:"address"`
	Port        *int    `json:"port"`
	Country     *string `json:"country"`
	Region      *string `json:"region"`
	City        *string `json:"city"`
	Enabled     *bool   `json:"enabled"`
	Weight      *int    `json:"weight"`
	Priority    *int    `json:"priority"`
	Default     *bool   `json:"default"`
	Backup      *bool   `json:"backup"`
	Maintenance *bool   `json:"maintenance"`
	Description *string `json:"description"`
}

func (in *nodeInput) applyTo(n *node.Node) error {
	if in.ID != nil {
		n.ID = strings.TrimSpace(*in.ID)
	}
	if in.Name != nil {
		n.Name = *in.Name
	}
	if in.Address != nil {
		raw := strings.TrimSpace(*in.Address)
		if in.Port != nil {
			if node.AddressHasPort(raw) {
				_, _, port, err := node.ParseAddress(raw)
				if err != nil {
					return err
				}
				if port != *in.Port {
					return fmt.Errorf("port %d conflicts with port in address %q", *in.Port, raw)
				}
				n.Address = raw
			} else {
				canonical, err := node.WithPort(raw, *in.Port)
				if err != nil {
					return err
				}
				n.Address = canonical
			}
		} else {
			n.Address = raw
		}
	} else if in.Port != nil {
		if n.Address == "" {
			return fmt.Errorf("port given without address")
		}
		canonical, err := node.WithPort(n.Address, *in.Port)
		if err != nil {
			return err
		}
		n.Address = canonical
	}
	if in.Country != nil {
		n.Country = *in.Country
	}
	if in.Region != nil {
		n.Region = *in.Region
	}
	if in.City != nil {
		n.City = *in.City
	}
	if in.Enabled != nil {
		n.Enabled = *in.Enabled
	}
	if in.Weight != nil {
		n.Weight = *in.Weight
	}
	if in.Priority != nil {
		n.Priority = *in.Priority
	}
	if in.Backup != nil {
		n.Backup = *in.Backup
	}
	if in.Maintenance != nil {
		n.Maintenance = *in.Maintenance
	}
	if in.Description != nil {
		n.Description = *in.Description
	}
	return nil
}

func (s *Server) handleNodesList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"nodes": s.app.NodeViews()})
}

func (s *Server) handleNodeCreate(w http.ResponseWriter, r *http.Request) {
	var in nodeInput
	if err := decodeJSON(w, r, maxAdminBody, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	if in.ID == nil || strings.TrimSpace(*in.ID) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	if in.Address == nil || strings.TrimSpace(*in.Address) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "address is required")
		return
	}
	n := node.Node{Enabled: true, Weight: node.DefaultWeight, Priority: node.DefaultPriority}
	if err := in.applyTo(&n); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_node", err.Error())
		return
	}
	if err := n.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_node", err.Error())
		return
	}
	rev, err := s.app.Store().Update("", func(c *config.Config) error {
		for _, existing := range c.Nodes {
			if existing.ID == n.ID {
				return fmt.Errorf("node id %q already exists", n.ID)
			}
		}
		c.Nodes = append(c.Nodes, n)
		if in.Default != nil && *in.Default {
			c.Scheduler.DefaultNode = n.ID
		}
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	view, _ := s.app.NodeView(n.ID)
	writeJSON(w, http.StatusCreated, map[string]any{"node": view, "revision": rev})
}

func (s *Server) handleNodeUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in nodeInput
	if err := decodeJSON(w, r, maxAdminBody, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	if in.ID != nil && strings.TrimSpace(*in.ID) != id {
		writeError(w, http.StatusBadRequest, "invalid_request", "node id cannot be changed")
		return
	}
	rev, err := s.app.Store().Update("", func(c *config.Config) error {
		idx := -1
		for i := range c.Nodes {
			if c.Nodes[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return errNodeNotFound
		}
		n := c.Nodes[idx]
		if err := in.applyTo(&n); err != nil {
			return err
		}
		n.ID = id
		if err := n.Validate(); err != nil {
			return err
		}
		c.Nodes[idx] = n
		if in.Default != nil {
			if *in.Default {
				c.Scheduler.DefaultNode = id
			} else if c.Scheduler.DefaultNode == id {
				c.Scheduler.DefaultNode = ""
			}
		}
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	view, _ := s.app.NodeView(id)
	writeJSON(w, http.StatusOK, map[string]any{"node": view, "revision": rev})
}

var errNodeNotFound = errors.New("node not found")

func (s *Server) handleNodeDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rev, err := s.app.Store().Update("", func(c *config.Config) error {
		idx := -1
		for i := range c.Nodes {
			if c.Nodes[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return errNodeNotFound
		}
		c.Nodes = append(c.Nodes[:idx], c.Nodes[idx+1:]...)
		if c.Scheduler.DefaultNode == id {
			c.Scheduler.DefaultNode = ""
		}
		for _, row := range c.RegionalCost {
			delete(row, id)
		}
		rules := c.Scheduler.Rules[:0]
		for _, rule := range c.Scheduler.Rules {
			if rule.NodeID != id {
				rules = append(rules, rule)
			}
		}
		c.Scheduler.Rules = rules
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.log.Info("nodes", "node deleted", "node_id", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revision": rev})
}

func (s *Server) handleNodeCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.app.NodeView(id); !ok {
		writeError(w, http.StatusNotFound, "not_found", "node not found")
		return
	}
	cfg := s.app.Store().Current()
	timeout := time.Duration(cfg.Health.TimeoutMs+2000) * time.Millisecond
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if _, ok := s.app.CheckNode(ctx, id); !ok {
		writeError(w, http.StatusNotFound, "not_found", "node not found")
		return
	}
	view, _ := s.app.NodeView(id)
	writeJSON(w, http.StatusOK, map[string]any{"node": view})
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNodeNotFound):
		writeError(w, http.StatusNotFound, "not_found", "node not found")
	case errors.Is(err, config.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "configuration was modified concurrently; reload and retry")
	default:
		msg := err.Error()
		if strings.Contains(msg, "invalid") || strings.Contains(msg, "unknown") || strings.Contains(msg, "required") ||
			strings.Contains(msg, "already exists") || strings.Contains(msg, "must") || strings.Contains(msg, "out of range") ||
			strings.Contains(msg, "conflicts") || strings.Contains(msg, "does not match") || strings.Contains(msg, "duplicate") {
			writeError(w, http.StatusBadRequest, "invalid_config", msg)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", msg)
	}
}

// Config --------------------------------------------------------------------------

func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.app.Store().Current()
	writeJSON(w, http.StatusOK, map[string]any{
		"config":            cfg.Sanitized(),
		"revision":          s.app.Store().Revision(),
		"loaded_at":         s.app.Store().LoadedAt(),
		"last_reload_error": s.app.Store().LastReloadError(),
		"path":              s.app.Store().Path(),
	})
}

type configPutRequest struct {
	Config   json.RawMessage `json:"config"`
	Revision string          `json:"revision"`
}

func (s *Server) handleConfigPut(w http.ResponseWriter, r *http.Request) {
	var req configPutRequest
	if err := decodeJSON(w, r, maxAdminBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	if len(req.Config) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "config is required")
		return
	}
	var next config.Config
	if err := json.Unmarshal(req.Config, &next); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_config", "invalid config object: "+err.Error())
		return
	}
	rev, err := s.app.Store().Update(req.Revision, func(c *config.Config) error {
		keepHash := c.Admin.PasswordHash
		*c = next
		c.Admin.PasswordHash = keepHash
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.log.Info("config", "configuration updated via API", "revision", rev, "remote", s.log.AnonymizeIP(remoteIP(r)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revision": rev})
}

func (s *Server) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	data, err := config.Marshal(s.app.Store().Current().Sanitized())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode configuration")
		return
	}
	w.Header().Set("Content-Type", "application/x-yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="rrm-config.yaml"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBody)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "failed to read body")
		return
	}
	parsed, err := config.Parse(data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	rev, err := s.app.Store().Update("", func(c *config.Config) error {
		keepHash := c.Admin.PasswordHash
		*c = *parsed
		c.Admin.PasswordHash = keepHash
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.log.Info("config", "configuration imported via API", "revision", rev, "nodes", len(parsed.Nodes), "remote", s.log.AnonymizeIP(remoteIP(r)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revision": rev, "nodes": len(parsed.Nodes)})
}

// Scheduler test -------------------------------------------------------------------

type schedulerTestRequest struct {
	SourceIP      string `json:"source_ip"`
	TargetIP      string `json:"target_ip"`
	SourceCountry string `json:"source_country"`
	TargetCountry string `json:"target_country"`
}

func (s *Server) handleSchedulerTest(w http.ResponseWriter, r *http.Request) {
	var req schedulerTestRequest
	if err := decodeJSON(w, r, maxAdminBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	countryRe := regexp.MustCompile(`^[A-Za-z]{2}$`)
	parseSide := func(ipStr, countryStr string) (hasIP bool, ip netip.Addr, country string, err error) {
		countryStr = strings.TrimSpace(countryStr)
		ipStr = strings.TrimSpace(ipStr)
		if countryStr != "" {
			if !countryRe.MatchString(countryStr) {
				return false, netip.Addr{}, "", fmt.Errorf("invalid country code %q (want ISO alpha-2)", countryStr)
			}
			return false, netip.Addr{}, strings.ToUpper(countryStr), nil
		}
		if ipStr == "" {
			return false, netip.Addr{}, "", fmt.Errorf("provide an IP address or a country code")
		}
		addr, perr := netip.ParseAddr(ipStr)
		if perr != nil {
			return false, netip.Addr{}, "", fmt.Errorf("invalid IP address %q", ipStr)
		}
		return true, addr.Unmap(), "", nil
	}
	srcHasIP, srcIP, srcCountry, err := parseSide(req.SourceIP, req.SourceCountry)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "source: "+err.Error())
		return
	}
	tgtHasIP, tgtIP, tgtCountry, err := parseSide(req.TargetIP, req.TargetCountry)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "target: "+err.Error())
		return
	}
	out := s.app.Simulate(app.SimulateInput{
		HasSourceIP: srcHasIP, HasTargetIP: tgtHasIP, SourceIP: srcIP, TargetIP: tgtIP,
		SourceCountry: srcCountry, TargetCountry: tgtCountry,
	})
	writeJSON(w, http.StatusOK, out)
}
