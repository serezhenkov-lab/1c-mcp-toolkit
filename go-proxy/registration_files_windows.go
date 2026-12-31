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
	announce := func(id string) error {
		// Same UTC epoch as the 1C client clock in clockRange (0001-01-01).
		stamp := time.Now().UnixMilli() - time.Time{}.UnixMilli()
		return publish(path, object{"version": 1, "id": id, "epoch": epoch, "published_ms": stamp})
	}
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
					} else if id, ok := strings.CutSuffix(name, ".leave.json"); ok && canonical(id) {
						r.acceptLeave(id, epoch)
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
	// The file name correlates one exchange. Renewals of a live form must
	// retain the lease even if disconnect crosses the renewal reply.
	attempt := id
	if v, ok := body["connection_attempt"]; ok {
		attempt, _ = v.(string)
		if !canonical(attempt) {
			return
		}
	}
	var b channelBinding
	reason := "stale_probe"
	if challenge != "" && (challenge == probe || challenge == previous) {
		b, reason = r.bind(name, db, instance, attempt, true, time.Now())
	}
	reply := object{"version": 1, "attempt": id, "epoch": epoch, "success": reason == "", "dynamic": b.dynamic && reason == "", "error": b.registrationReason(name, db, reason)}
	if reason == "" {
		reply["lease"] = r.receipt(name, instance, attempt)
		if body[debugJournalCap] == true && r.registerJournal(name, instance, reply["lease"].(string), true) != nil {
			reply[debugJournalCap] = true
			local, _ := body["debug_local"].(string)
			r.localDebugForm(name, instance, reply["lease"].(string), local)
		}
		if attempt != id {
			reply["connection_attempt"] = attempt
		}
	}
	if publish(filepath.Join(r.folder, id+".reply.json"), reply) == nil {
		os.Remove(path)
	}
}

func (r *channelRegistry) acceptLeave(id, epoch string) {
	path := filepath.Join(r.folder, id+".leave.json")
	if plain(path, false) != nil {
		return
	}
	body, err := readObject(path, 4096)
	name, _ := body["channel"].(string)
	instance, _ := body["instance"].(string)
	attempt, _ := body["attempt"].(string)
	lease, _ := body["lease"].(string)
	if err != nil || body["version"] != json.Number("1") || body["request"] != id || !validChannel.MatchString(name) || !canonical(instance) || !canonical(attempt) || !canonical(lease) {
		os.Remove(path)
		return
	}
	state := "stale_epoch"
	if body["epoch"] == epoch {
		state = r.leave(name, instance, attempt, lease, true)
	}
	if publish(filepath.Join(r.folder, id+".reply.json"), object{"version": 1, "request": id, "epoch": epoch, "attempt": attempt, "lease": lease, "state": state}) == nil {
		os.Remove(path)
	}
}
