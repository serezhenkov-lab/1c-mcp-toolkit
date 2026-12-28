//go:build toolkit_dev

// Package rdpenv binds each binary to one RDP transport at build time.
package rdpenv

const (
	Dev        = true
	Channel    = "MCPDEV1"
	PipePrefix = `\\.\pipe\1c-mcp-toolkit-dev1-`
	Suffix     = "-Dev"
)
