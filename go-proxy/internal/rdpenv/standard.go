//go:build !toolkit_dev

// Package rdpenv binds each binary to one RDP transport at build time.
package rdpenv

const (
	Dev        = false
	Channel    = "MCPDVC1"
	PipePrefix = `\\.\pipe\1c-mcp-toolkit-dvc1-`
	Suffix     = ""
)
