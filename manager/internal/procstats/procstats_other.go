//go:build !darwin && !linux

package procstats

// Read is a no-op on unsupported platforms.
func Read() Info { return Info{} }
