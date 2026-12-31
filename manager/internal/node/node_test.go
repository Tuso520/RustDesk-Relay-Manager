package node

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestParseAddress(t *testing.T) {
	valid := []struct {
		in, canonical, host string
		port                int
	}{
		{"rust-sg.mq1.cn:21117", "rust-sg.mq1.cn:21117", "rust-sg.mq1.cn", 21117},
		{"rust-sg.mq1.cn", "rust-sg.mq1.cn:21117", "rust-sg.mq1.cn", 21117},
		{"Rust-SG.MQ1.CN", "rust-sg.mq1.cn:21117", "rust-sg.mq1.cn", 21117},
		{"203.0.113.10:21118", "203.0.113.10:21118", "203.0.113.10", 21118},
		{"203.0.113.10", "203.0.113.10:21117", "203.0.113.10", 21117},
		{"[2001:db8::1]:21117", "[2001:db8::1]:21117", "2001:db8::1", 21117},
		{"[2001:DB8::1]", "[2001:db8::1]:21117", "2001:db8::1", 21117},
		{"2001:db8::1", "[2001:db8::1]:21117", "2001:db8::1", 21117},
		{"  relay.example.com:21119  ", "relay.example.com:21119", "relay.example.com", 21119},
	}
	for _, tc := range valid {
		canonical, host, port, err := ParseAddress(tc.in)
		if err != nil {
			t.Errorf("ParseAddress(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if canonical != tc.canonical || host != tc.host || port != tc.port {
			t.Errorf("ParseAddress(%q) = (%q,%q,%d), want (%q,%q,%d)", tc.in, canonical, host, port, tc.canonical, tc.host, tc.port)
		}
	}
	invalid := []string{
		"", "   ", "host:0", "host:65536", "host:abc", "http://relay.example.com:21117", "relay.example.com/path",
		"host name", "-bad.example.com", "bad-.example.com", "a..b.example.com", "[2001:db8::1", "[not-v6]:21117",
		"[2001:db8::1]x", "relay@evil", "host:21117:1", strings.Repeat("a", 260) + ".com",
	}
	for _, in := range invalid {
		if _, _, _, err := ParseAddress(in); err == nil {
			t.Errorf("ParseAddress(%q) expected error, got nil", in)
		}
	}
}

func TestNodeValidateNormalizes(t *testing.T) {
	n := Node{ID: "sg-01", Name: " 新加坡中继 ", Address: "Rust-SG.mq1.cn", Country: "sg", Region: "as", Weight: 100, Priority: 10, Enabled: true}
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if n.Address != "rust-sg.mq1.cn:21117" || n.Country != "SG" || n.Region != "AS" || n.Name != "新加坡中继" {
		t.Fatalf("unexpected normalization: %+v", n)
	}
	bad := []Node{
		{ID: "SG-01", Name: "x", Address: "a.example.com:21117", Weight: 10}, // uppercase id
		{ID: "a b", Name: "x", Address: "a.example.com:21117", Weight: 10},   // space in id
		{ID: "ok-1", Name: "", Address: "a.example.com:21117", Weight: 10},   // empty name
		{ID: "ok-1", Name: "x", Address: "bad host", Weight: 10},             // bad address
		{ID: "ok-1", Name: "x", Address: "a.example.com:21117", Weight: 101}, // weight range
		{ID: "ok-1", Name: "x", Address: "a.example.com:21117", Weight: 10, Priority: 1001},
		{ID: "ok-1", Name: "x", Address: "a.example.com:21117", Weight: 10, Country: "SGP"},
		{ID: "ok-1", Name: "x", Address: "a.example.com:21117", Weight: 10, Region: "TOOLONGREGIONNAME"},
	}
	for i, bn := range bad {
		if err := bn.Validate(); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, bn)
		}
	}
}

func TestYAMLDefaultsAndStrictKeys(t *testing.T) {
	var n Node
	if err := yaml.Unmarshal([]byte("id: a\nname: A\naddress: a.example.com:21117\n"), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !n.Enabled || n.Weight != DefaultWeight || n.Priority != DefaultPriority {
		t.Fatalf("defaults not applied: %+v", n)
	}
	var n2 Node
	if err := yaml.Unmarshal([]byte("id: a\nname: A\naddress: a.example.com\nenabled: false\nweight: 7\npriority: 3\n"), &n2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if n2.Enabled || n2.Weight != 7 || n2.Priority != 3 {
		t.Fatalf("explicit values not honored: %+v", n2)
	}
	var n3 Node
	if err := yaml.Unmarshal([]byte("id: a\nname: A\naddress: x\nstatuz: online\n"), &n3); err == nil {
		t.Fatalf("expected unknown field error")
	}
	// Round-trip keeps explicit defaults.
	out, err := yaml.Marshal(n)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), "enabled: true") || !strings.Contains(string(out), "weight: 100") {
		t.Fatalf("marshal output missing explicit defaults: %s", out)
	}
}

func TestAddressHelpers(t *testing.T) {
	cases := map[string]bool{
		"relay.example.com":       false,
		"relay.example.com:21117": true,
		"1.2.3.4":                 false,
		"1.2.3.4:21117":           true,
		"[2001:db8::1]":           false,
		"[2001:db8::1]:21117":     true,
		"2001:db8::1":             false,
	}
	for in, want := range cases {
		if got := AddressHasPort(in); got != want {
			t.Errorf("AddressHasPort(%q)=%v want %v", in, got, want)
		}
	}
	c, err := WithPort("relay.example.com", 12345)
	if err != nil || c != "relay.example.com:12345" {
		t.Fatalf("WithPort: %q %v", c, err)
	}
	c, err = WithPort("[2001:db8::1]:21117", 12345)
	if err != nil || c != "[2001:db8::1]:12345" {
		t.Fatalf("WithPort v6: %q %v", c, err)
	}
	if _, err := WithPort("relay.example.com", 0); err == nil {
		t.Fatal("expected invalid port error")
	}
}
