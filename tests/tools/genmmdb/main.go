// Command genmmdb writes a synthetic GeoLite2-Country-shaped MMDB from a
// "CIDR country" list read as "CIDR|COUNTRY" lines (stdin or -in) to an output file.
// Used by the end-to-end test environment to map loopback aliases to countries.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

func main() {
	in := flag.String("in", "", "input file with CIDR|COUNTRY lines (default: stdin)")
	out := flag.String("out", "", "output MMDB path (required)")
	epoch := flag.Int64("epoch", 1700000000, "build epoch to embed")
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "usage: genmmdb -out <path> [-in <file>]  (lines: CIDR|COUNTRY)")
		os.Exit(2)
	}
	tree, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType: "GeoLite2-Country", RecordSize: 24, IPVersion: 6,
		IncludeReservedNetworks: true, DisableMetadataPointers: true,
		BuildEpoch: *epoch,
	})
	if err != nil {
		fail("create writer: %v", err)
	}
	src := os.Stdin
	if *in != "" {
		f, err := os.Open(*in)
		if err != nil {
			fail("open %s: %v", *in, err)
		}
		defer f.Close()
		src = f
	}
	sc := bufio.NewScanner(src)
	n := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 {
			fail("bad line %q (want CIDR|COUNTRY)", line)
		}
		prefix, err := netip.ParsePrefix(strings.TrimSpace(parts[0]))
		if err != nil {
			fail("bad CIDR %q: %v", parts[0], err)
		}
		country := strings.ToUpper(strings.TrimSpace(parts[1]))
		ipnet := &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen())}
		rec := mmdbtype.Map{
			"country":            mmdbtype.Map{"iso_code": mmdbtype.String(country)},
			"registered_country": mmdbtype.Map{"iso_code": mmdbtype.String(country)},
		}
		if err := tree.Insert(ipnet, rec); err != nil {
			fail("insert %s: %v", prefix, err)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		fail("read input: %v", err)
	}
	f, err := os.Create(*out)
	if err != nil {
		fail("create %s: %v", *out, err)
	}
	if _, err := tree.WriteTo(f); err != nil {
		fail("write: %v", err)
	}
	if err := f.Close(); err != nil {
		fail("close: %v", err)
	}
	fmt.Printf("wrote %s (%d networks)\n", *out, n)
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "genmmdb: "+format+"\n", a...)
	os.Exit(1)
}
