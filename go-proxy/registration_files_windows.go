package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

func ensureDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	return plain(path, true)
}

func (r *channelRegistry) startFiles() error {
	if r.cfg.exchange == "" {
		return os.ErrNotExist
	}
	if err := os.MkdirAll(r.cfg.exchange, 0700); err != nil {
		return err
	}
	if err := plain(r.cfg.exchange, true); err != nil {
		return err
	}
	if err := ensureDirectory(r.folder); err != nil {
		return err
	}
	if err := ensureDirectory(filepath.Join(r.folder, "files")); err != nil {
		return err
	}
	lock, err := lockDir(r.folder)
	if err != nil {
		return err
	}
	r.locks = append(r.locks, lock)
	if err := r.resumeDeliveries(); err != nil {
		return err
	}
	epoch, probe := uuid.NewString(), uuid.NewString()
	path := filepath.Join(r.folder, "probe.json")
	announce := func(id string) error { return publish(path, object{"version": 1, "id": id, "epoch": epoch}) }
	if err := announce(probe); err != nil {
		return err
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			if plain(r.folder, true) == nil {
				os.Remove(path)
			}
		}()
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		renewed := time.Now()
		var previous string
		var directory *os.File
		defer func() {
			if directory != nil {
				directory.Close()
			}
		}()
		for {
			select {
			case <-r.ctx.Done():
				return
			case now := <-ticker.C:
				if plain(r.folder, true) != nil {
					continue
				}
				if now.Sub(renewed) >= 20*time.Second {
					next := uuid.NewString()
					if announce(next) != nil {
						continue
					}
					previous, probe, renewed = probe, next, now
				}
				if directory == nil {
					directory, _ = os.Open(r.folder)
					if directory == nil {
						continue
					}
				}
				names, err := directory.Readdirnames(128)
				if err != nil || len(names) < 128 {
					directory.Close()
					directory = nil
				}
				for _, name := range names {
					if r.ctx.Err() != nil {
						return
					}
					if id, ok := strings.CutSuffix(name, ".join.json"); ok && canonical(id) {
						r.acceptFile(id, epoch, probe, previous)
					} else if id, ok := strings.CutSuffix(name, ".reply.json"); ok && canonical(id) {
						path := filepath.Join(r.folder, name)
						if f, err := os.Lstat(path); err == nil && f.Mode().IsRegular() && now.Sub(f.ModTime()) > 2*time.Minute {
							os.Remove(path)
						}
					}
				}
			}
		}
	}()
	return nil
}

// The request supplies identifiers only. Paths and response names belong to the proxy.
func (r *channelRegistry) acceptFile(id, epoch, probe, previous string) {
	path := filepath.Join(r.folder, id+".join.json")
	if plain(path, false) != nil {
		return
	}
	body, err := readObject(path, 4096)
	if err != nil || body["version"] != json.Number("1") || body["attempt"] != id {
		os.Remove(path)
		return
	}
	name, _ := body["channel"].(string)
	db, _ := body["database_id"].(string)
	instance, _ := body["instance"].(string)
	challenge, _ := body["probe"].(string)
	var b channelBinding
	reason := "stale_probe"
	if challenge != "" && (challenge == probe || challenge == previous) {
		b, reason = r.bind(name, db, instance, id, true, time.Now())
	}
	reply := object{"version": 1, "attempt": id, "epoch": epoch, "success": reason == "", "dynamic": b.dynamic && reason == "", "error": reason}
	if publish(filepath.Join(r.folder, id+".reply.json"), reply) == nil {
		os.Remove(path)
	}
}
