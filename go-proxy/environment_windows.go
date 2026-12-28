package main

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Resolve the dev paths before reading a config or opening a database. The
// dev binary cannot inherit a production launcher or its journal override.
func devPaths(local, config, exchange, journal, inherited string) (string, string, string, error) {
	if config != "" || exchange != "" || journal != "" || inherited != "" {
		return "", "", "", errors.New("dev uses a dedicated local profile; path overrides are disabled")
	}
	dir := filepath.Join(local, "1C-MCP-Toolkit-Dev")
	cfg := filepath.Join(dir, "config.json")
	files := filepath.Join(dir, "exchange")
	db := filepath.Join(dir, "journal", "operations.sqlite3")
	for _, name := range []string{dir, cfg, files, filepath.Dir(db), db, filepath.Join(dir, "journal", "rdp")} {
		p, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return "", "", "", err
		}
		attrs, err := windows.GetFileAttributes(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return "", "", "", errors.New("invalid dev profile path")
		}
	}
	return cfg, files, db, nil
}

func (cfg settings) checkEnvironment(dev bool, port int) error {
	if dev {
		if cfg.RDPEnvironment != "dev" || !cfg.RDP || cfg.Port != 49371 || (port != 0 && port != 49371) {
			return errors.New("dev requires rdp_environment=dev, rdp_dvc and port 49371")
		}
	} else if cfg.RDPEnvironment != "" && cfg.RDPEnvironment != "standard" {
		return errors.New("wrong RDP environment for this build")
	}
	return nil
}
