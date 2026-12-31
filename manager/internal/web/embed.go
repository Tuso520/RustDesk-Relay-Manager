// Package web embeds the static management UI into the relay-manager binary.
package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var raw embed.FS

// FS returns the embedded static UI file system (index.html at the root).
func FS() fs.FS {
	sub, err := fs.Sub(raw, "static")
	if err != nil {
		panic(err)
	}
	return sub
}
