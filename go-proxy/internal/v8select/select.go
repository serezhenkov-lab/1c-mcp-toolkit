// Package v8select implements the deterministic part of Harness db-list.
// Inputs are selection metadata only. Callers keep logins and paths to bases private.
package v8select

import (
	"errors"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	ErrDatabase = errors.New("choose_database")
	ErrPlatform = errors.New("choose_platform")
)

type Entry struct {
	ID, Name, V8Path  string
	Aliases, Branches []string
}

func Valid(entries []Entry) bool {
	seen := make(map[string]bool, len(entries))
	for _, d := range entries {
		if strings.TrimSpace(d.ID) == "" || seen[d.ID] {
			return false
		}
		seen[d.ID] = true
	}
	return len(entries) > 0
}

// Database returns a position in this exact snapshot. Ties at the winning
// priority require an explicit choice; never fall through to a lower priority.
func Database(entries []Entry, explicit, branch, fallback string) (int, error) {
	if !Valid(entries) {
		return -1, ErrDatabase
	}
	rank, best, tied := 4, -1, false
	for i, d := range entries {
		level := 4
		if explicit != "" {
			switch {
			case d.ID == explicit:
				level = 0
			case slices.ContainsFunc(d.Aliases, func(a string) bool { return strings.EqualFold(a, explicit) }):
				level = 1
			case strings.EqualFold(d.Name, explicit):
				level = 2
			}
		} else {
			switch {
			case branch != "" && slices.Contains(d.Branches, branch):
				level = 0
			case branch != "" && slices.ContainsFunc(d.Branches, func(pattern string) bool { ok, _ := path.Match(pattern, branch); return ok }):
				level = 1
			case d.ID == fallback:
				level = 2
			}
		}
		if level < rank {
			rank, best, tied = level, i, false
		} else if level == rank {
			tied = true
		}
	}
	if best < 0 || tied {
		return -1, ErrDatabase
	}
	return best, nil
}

type Platform struct {
	Version, Client string
	// Only the local Harness adapter supplies Bin. RDP compares versions,
	// never a path from the PC against a terminal installation path.
	Bin string
}

var version = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)

func parts(s string) ([4]uint32, bool) {
	var n [4]uint32
	if !version.MatchString(s) {
		return n, false
	}
	for i, v := range strings.Split(s, ".") {
		u, e := strconv.ParseUint(v, 10, 32)
		if e != nil {
			return n, false
		}
		n[i] = uint32(u)
	}
	return n, true
}

func cleanBin(s, client string) string {
	s = path.Clean(strings.ReplaceAll(s, "\\", "/"))
	if strings.EqualFold(path.Base(s), client+".exe") {
		s = path.Dir(s)
	}
	return s
}

// Choose among the caller's allowed installations only. A specified version
// or bin must exist; auto-detection is used only if all three hints are empty.
func Choose(platforms []Platform, client, explicit, entry, project string) (int, error) {
	hint := explicit
	if hint == "" {
		hint = entry
	}
	if hint == "" {
		hint = project
	}
	want, bin := hint, ""
	if hint != "" && !version.MatchString(hint) {
		bin = cleanBin(hint, client)
		dir := bin
		if strings.EqualFold(path.Base(dir), "bin") {
			dir = path.Dir(dir)
		}
		want = path.Base(dir)
	}
	best, tied := -1, false
	var highest [4]uint32
	for i, p := range platforms {
		if p.Client != client {
			continue
		}
		if bin != "" && p.Bin != "" {
			if !strings.EqualFold(cleanBin(p.Bin, client), bin) {
				continue
			}
		} else if hint != "" && p.Version != want {
			continue
		}
		n, ok := parts(p.Version)
		if !ok {
			continue
		}
		if best < 0 || slices.Compare(n[:], highest[:]) > 0 {
			highest, best, tied = n, i, false
		} else if n == highest {
			tied = true
		}
	}
	if best < 0 || tied {
		return -1, ErrPlatform
	}
	return best, nil
}
