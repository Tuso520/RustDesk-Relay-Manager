// Package version holds build-time version information for the Relay Manager.
package version

// APIVersion is the local HTTP API version served by the manager.
const APIVersion = "1"

// Build metadata overridden at link time via -ldflags "-X ...".
var (
	// Version is the semantic version of the Go Relay Manager.
	Version = "1.0.0"
	// Commit is the git commit the binary was built from.
	Commit = "dev"
	// BuildTime is the UTC build timestamp.
	BuildTime = "unknown"
)

// Info is the JSON shape returned by /api/v1/version for the manager itself.
type Info struct {
	Version    string `json:"version"`
	Commit     string `json:"commit"`
	BuildTime  string `json:"build_time"`
	APIVersion string `json:"api_version"`
}

// Get returns the manager version info.
func Get() Info {
	return Info{Version: Version, Commit: Commit, BuildTime: BuildTime, APIVersion: APIVersion}
}
