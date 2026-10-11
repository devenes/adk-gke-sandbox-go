package observatory

import (
	"embed"
	"io/fs"
)

//go:embed ui/*
var embeddedUIFS embed.FS

// DefaultStaticFS returns the embedded Agent Sandbox Observatory single-page application filesystem.
func DefaultStaticFS() fs.FS {
	sub, err := fs.Sub(embeddedUIFS, "ui")
	if err != nil {
		return embeddedUIFS
	}
	return sub
}
