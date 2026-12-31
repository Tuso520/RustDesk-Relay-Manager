// Package node defines the relay node model, canonical address handling and validation.
package node

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultRelayPort is the official RustDesk relay port used when a node address has no port.
	DefaultRelayPort = 21117
	// DefaultWeight is applied when weight is omitted.
	DefaultWeight = 100
	// DefaultPriority is applied when priority is omitted.
	DefaultPriority = 10
)

// Node is a relay node managed by the Relay Manager. Runtime health fields are kept
// separately (see health.State) so the persisted configuration stays clean.
type Node struct {
	ID          string `yaml:"id" json:"id"`
	Name        string `yaml:"name" json:"name"`
	Address     string `yaml:"address" json:"address"`
	Country     string `yaml:"country,omitempty" json:"country"`
	Region      string `yaml:"region,omitempty" json:"region"`
	City        string `yaml:"city,omitempty" json:"city"`
	Enabled     bool   `yaml:"enabled" json:"enabled"`
	Weight      int    `yaml:"weight" json:"weight"`
	Priority    int    `yaml:"priority" json:"priority"`
	Backup      bool   `yaml:"backup,omitempty" json:"backup"`
	Maintenance bool   `yaml:"maintenance,omitempty" json:"maintenance"`
	Description string `yaml:"description,omitempty" json:"description"`
}

// nodeAlias avoids infinite recursion in UnmarshalYAML/MarshalYAML.
type nodeAlias struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Address     string `yaml:"address"`
	Country     string `yaml:"country"`
	Region      string `yaml:"region"`
	City        string `yaml:"city"`
	Enabled     *bool  `yaml:"enabled"`
	Weight      *int   `yaml:"weight"`
	Priority    *int   `yaml:"priority"`
	Backup      bool   `yaml:"backup"`
	Maintenance bool   `yaml:"maintenance"`
	Description string `yaml:"description"`
}

var allowedNodeKeys = map[string]bool{
	"id": true, "name": true, "address": true, "country": true, "region": true, "city": true,
	"enabled": true, "weight": true, "priority": true, "backup": true, "maintenance": true, "description": true,
}

// UnmarshalYAML applies defaults (enabled=true, weight=100, priority=10) and rejects unknown keys.
func (n *Node) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("node entry must be a mapping")
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		if !allowedNodeKeys[key] {
			return fmt.Errorf("line %d: unknown node field %q", value.Content[i].Line, key)
		}
	}
	var a nodeAlias
	if err := value.Decode(&a); err != nil {
		return err
	}
	*n = Node{
		ID: a.ID, Name: a.Name, Address: a.Address, Country: a.Country, Region: a.Region, City: a.City,
		Enabled: true, Weight: DefaultWeight, Priority: DefaultPriority,
		Backup: a.Backup, Maintenance: a.Maintenance, Description: a.Description,
	}
	if a.Enabled != nil {
		n.Enabled = *a.Enabled
	}
	if a.Weight != nil {
		n.Weight = *a.Weight
	}
	if a.Priority != nil {
		n.Priority = *a.Priority
	}
	return nil
}

// MarshalYAML emits all fields explicitly so config files round-trip deterministically.
func (n Node) MarshalYAML() (any, error) {
	return nodeAlias{
		ID: n.ID, Name: n.Name, Address: n.Address, Country: n.Country, Region: n.Region, City: n.City,
		Enabled: boolPtr(n.Enabled), Weight: intPtr(n.Weight), Priority: intPtr(n.Priority),
		Backup: n.Backup, Maintenance: n.Maintenance, Description: n.Description,
	}, nil
}

func boolPtr(b bool) *bool { return &b }
func intPtr(i int) *int    { return &i }

// Clone returns a deep copy of the node.
func (n Node) Clone() Node { return n }

// HostPort splits the canonical address into host and port.
func (n Node) HostPort() (string, int) {
	_, host, port, err := ParseAddress(n.Address)
	if err != nil {
		return n.Address, DefaultRelayPort
	}
	return host, port
}

var (
	idRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	hostnameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	countryRe  = regexp.MustCompile(`^[A-Z]{2}$`)
)

// ParseAddress parses and canonicalizes a relay address of the form host, host:port,
// [ipv6], [ipv6]:port or IPv4:port. The relay port defaults to 21117 when omitted.
// It returns the canonical "host:port" string (lower-case host, port always present).
func ParseAddress(raw string) (canonical string, host string, port int, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", 0, fmt.Errorf("address is empty")
	}
	if len(s) > 300 {
		return "", "", 0, fmt.Errorf("address is too long")
	}
	if strings.ContainsAny(s, " \t\r\n/\\?#@") {
		return "", "", 0, fmt.Errorf("address contains invalid characters")
	}
	var portStr string
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 {
			return "", "", 0, fmt.Errorf("unterminated IPv6 literal")
		}
		h := s[1:end]
		ip, perr := netip.ParseAddr(h)
		if perr != nil || !ip.Is6() {
			return "", "", 0, fmt.Errorf("invalid IPv6 address in brackets")
		}
		rest := s[end+1:]
		switch {
		case rest == "":
			port = DefaultRelayPort
		case strings.HasPrefix(rest, ":"):
			portStr = rest[1:]
		default:
			return "", "", 0, fmt.Errorf("unexpected characters after IPv6 literal")
		}
		if portStr != "" {
			p, perr := parsePort(portStr)
			if perr != nil {
				return "", "", 0, perr
			}
			port = p
		}
		host = ip.String()
		canonical = fmt.Sprintf("[%s]:%d", host, port)
		return canonical, host, port, nil
	}
	colons := strings.Count(s, ":")
	switch {
	case colons == 0:
		host, port = s, DefaultRelayPort
	case colons == 1:
		idx := strings.Index(s, ":")
		h := s[:idx]
		p, perr := parsePort(s[idx+1:])
		if perr != nil {
			return "", "", 0, perr
		}
		host, port = h, p
	default:
		// Multiple colons without brackets: accept only a bare IPv6 literal with default port.
		ip, perr := netip.ParseAddr(s)
		if perr != nil || !ip.Is6() {
			return "", "", 0, fmt.Errorf("invalid address (IPv6 literals must be bracketed when a port is given)")
		}
		host = ip.String()
		port = DefaultRelayPort
		canonical = fmt.Sprintf("[%s]:%d", host, port)
		return canonical, host, port, nil
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return "", "", 0, fmt.Errorf("host is empty")
	}
	if ip, perr := netip.ParseAddr(host); perr == nil {
		host = ip.String()
	} else if len(host) > 253 || !hostnameRe.MatchString(host) {
		return "", "", 0, fmt.Errorf("invalid host %q", host)
	}
	canonical = net.JoinHostPort(host, strconv.Itoa(port))
	return canonical, host, port, nil
}

func parsePort(s string) (int, error) {
	if s == "" || len(s) > 5 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("invalid port %q (want 1-65535)", s)
	}
	return p, nil
}

// Validate checks all node fields and normalizes address/country/region in place.
func (n *Node) Validate() error {
	if !idRe.MatchString(n.ID) {
		return fmt.Errorf("invalid node id %q (want lowercase letters, digits, '.', '_', '-', max 32 chars, starting with alphanumeric)", n.ID)
	}
	name := strings.TrimSpace(n.Name)
	if name == "" {
		return fmt.Errorf("node %s: name is required", n.ID)
	}
	if len([]rune(name)) > 64 {
		return fmt.Errorf("node %s: name too long (max 64 characters)", n.ID)
	}
	n.Name = name
	canonical, _, _, err := ParseAddress(n.Address)
	if err != nil {
		return fmt.Errorf("node %s: %w", n.ID, err)
	}
	n.Address = canonical
	n.Country = strings.ToUpper(strings.TrimSpace(n.Country))
	if n.Country != "" && !countryRe.MatchString(n.Country) {
		return fmt.Errorf("node %s: invalid country %q (want ISO 3166-1 alpha-2 like SG)", n.ID, n.Country)
	}
	n.Region = strings.ToUpper(strings.TrimSpace(n.Region))
	if len(n.Region) > 16 {
		return fmt.Errorf("node %s: region too long (max 16 characters)", n.ID)
	}
	n.City = strings.TrimSpace(n.City)
	if len([]rune(n.City)) > 64 {
		return fmt.Errorf("node %s: city too long (max 64 characters)", n.ID)
	}
	if n.Weight < 0 || n.Weight > 100 {
		return fmt.Errorf("node %s: weight %d out of range (0-100)", n.ID, n.Weight)
	}
	if n.Priority < 0 || n.Priority > 1000 {
		return fmt.Errorf("node %s: priority %d out of range (0-1000)", n.ID, n.Priority)
	}
	if len([]rune(n.Description)) > 255 {
		return fmt.Errorf("node %s: description too long (max 255 characters)", n.ID)
	}
	return nil
}

// RelayAddress returns the canonical "host:port" used by clients to reach the relay.
func (n Node) RelayAddress() string { return n.Address }

// AddressHasPort reports whether the raw address string explicitly contains a port.
func AddressHasPort(raw string) bool {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") {
		return strings.Contains(s, "]:")
	}
	if strings.Count(s, ":") == 1 {
		return true
	}
	return false
}

// WithPort returns the canonical host:port for a host (or host:port) and a port override.
func WithPort(raw string, port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid port %d (want 1-65535)", port)
	}
	canonical, _, _, err := ParseAddress(raw)
	if err != nil {
		return "", err
	}
	host, _, err := net.SplitHostPort(canonical)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}
