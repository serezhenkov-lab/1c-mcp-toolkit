package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type hostOwner struct {
	identity          [5]string
	tools             map[string]bool
	lease, generation string
}

var hostTools = map[string]bool{"execute_query": true, "get_metadata": true, "get_event_log": true, "get_object_by_link": true, "get_link_of_object": true, "find_references_to_object": true, "get_access_rights": true, "get_bsl_syntax_help": true, "execute_code": true}

func (l *lane) legacy() bool {
	return l.legacyPoll("", "")
}

func (l *lane) legacyPoll(instance, attempt string) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.retired || l.registration.database != "" {
		return false
	}
	changed := l.host != nil || l.hostReleased
	if l.host != nil {
		if time.Since(l.lastSeen) < time.Minute || l.active != nil {
			return false
		}
		l.host = nil
		l.epoch++
	}
	// Legacy clients only have the existing poll. If available, also pin
	// the instance/attempt headers without making them mandatory.
	now := time.Now()
	if l.contactExpiredLocked(now) || !l.lastSeen.IsZero() &&
		(l.legacyInstance != instance || l.legacyAttempt != attempt) {
		l.endRegistrationLocked()
	}
	l.legacyInstance, l.legacyAttempt = instance, attempt
	l.hostReleased = false
	l.lastSeen = now
	l.available.Store(true)
	if changed {
		l.publishLocked(false)
	}
	return true
}

func (l *lane) register(id [5]string, caps map[string]bool) (object, bool) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.retired || l.registration.database != "" {
		return nil, false
	}
	same := l.host != nil && l.host.identity == id
	if same && !maps.Equal(l.host.tools, caps) {
		return nil, false
	}
	if !same {
		if !l.lastSeen.IsZero() && (time.Since(l.lastSeen) < time.Minute || l.active != nil) {
			return nil, false
		}
		l.epoch++
		l.host = &hostOwner{id, caps, strings.ReplaceAll(uuid.NewString(), "-", ""), strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))}
	}
	l.hostReleased = false
	l.lastSeen = time.Now()
	l.available.Store(true)
	if !same {
		l.publishLocked(false)
	}
	return object{"version": 1, "finalization_owner": "proxy", "lease": l.host.lease, "generation": l.host.generation, "anonymization": false, "format": "json"}, true
}
func (l *lane) bound(lease string) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.host == nil {
		return lease == ""
	}
	if lease != l.host.lease {
		return false
	}
	l.lastSeen = time.Now()
	return true
}
func (l *lane) permission(tool string, args object) (uint64, string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.epoch, l.permissionLocked(tool, args, time.Now())
}

func (l *lane) permissionLocked(tool string, args object, now time.Time) string {
	if l.retired || l.parked || l.contactExpiredLocked(now) {
		return "consumer_unavailable"
	}
	if l.pendingHTTP != "" && l.findLocked(l.pendingHTTP) == nil {
		return "reconciliation_required"
	}
	if l.fileChannel && (l.blocked || l.slowLocked()) {
		return "file_channel_blocked"
	}
	if l.restricted != "" && tool != "execute_query" {
		return "file_channel_read_only"
	}
	if l.hostReleased {
		return "consumer_changed"
	}
	if l.host != nil {
		if tool == "execute_code" && args["execution_context"] == "client" {
			return "client_context_unavailable"
		}
		if !l.host.tools[tool] {
			return "tool_unavailable"
		}
	}
	return ""
}
func (l *lane) release(lease string) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.host == nil || l.host.lease != lease {
		return false
	}
	if j := l.active; j != nil {
		if j.journal != nil {
			j.journal.abandon(j.id, "consumer_changed")
		}
		j.done <- failure("consumer_changed")
		l.removeLocked(j)
	}
	l.host = nil
	l.hostReleased = true
	l.epoch++
	l.lastSeen = time.Time{}
	l.available.Store(false)
	l.publishLocked(false)
	return true
}

func commandStates(l *lane, r *http.Request) (object, error) {
	items := []object{}
	if val := r.URL.Query().Get("ids"); val != "" {
		ids := strings.Split(val, ",")
		if len(ids) > 16 {
			return nil, errors.New("at most 16 command IDs are allowed")
		}
		for _, id := range ids {
			if len(id) == 0 || len(id) > 36 {
				return nil, errors.New("invalid command ID")
			}
			ms := l.remaining(id)
			items = append(items, object{"id": id, "active": ms > 0, "remaining_ms": ms})
		}
	}
	return object{"version": 1, "items": items}, nil
}

func mountHost(mux *http.ServeMux, laneFor func(*http.Request) *lane, registry *channelRegistry) {
	mux.HandleFunc("POST /1c/host/register", func(w http.ResponseWriter, r *http.Request) {
		l := laneFor(r)
		if l.fileChannel {
			writeJSON(w, 409, failure("file channel"))
			return
		}
		var b struct {
			Version                             int
			FinalizationOwner                   string `json:"finalization_owner"`
			Base, Registration, Instance, Epoch string
			User                                *string
			Tools                               []string
			AnonConfirm                         bool `json:"anon_confirm"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if dec.Decode(&b) != nil || dec.Decode(new(any)) != io.EOF || b.Version != 1 || b.FinalizationOwner != "proxy" || b.User == nil || b.Tools == nil || b.AnonConfirm {
			writeJSON(w, 400, failure("invalid host registration"))
			return
		}
		id := [5]string{b.Base, b.Registration, *b.User, b.Instance, b.Epoch}
		for i, v := range id {
			if len([]rune(v)) > 512 || i != 2 && v == "" {
				writeJSON(w, 400, failure("invalid host identity"))
				return
			}
		}
		caps := map[string]bool{}
		for _, name := range b.Tools {
			if !hostTools[name] {
				writeJSON(w, 400, failure("invalid host capability"))
				return
			}
			caps[name] = true
		}
		var body object
		if !registry.claimLegacy(l, func() bool {
			var ok bool
			body, ok = l.register(id, caps)
			return ok
		}) {
			writeJSON(w, 409, failure("channel busy"))
			return
		}
		writeJSON(w, 200, body)
	})
	mux.HandleFunc("/1c/host/{action}", func(w http.ResponseWriter, r *http.Request) {
		l := laneFor(r)
		lease := r.Header.Get("X-MCP-Host-Lease")
		if lease == "" || !l.bound(lease) {
			writeJSON(w, 409, failure("server host registration required"))
			return
		}
		switch r.Method + " " + r.PathValue("action") {
		case "GET poll":
			timeout := 1.0
			var err error
			if t := r.URL.Query().Get("timeout"); t != "" {
				timeout, err = strconv.ParseFloat(t, 64)
			}
			if err != nil || math.IsNaN(timeout) || timeout < 0 || timeout > 5 {
				writeJSON(w, 400, failure("invalid timeout"))
				return
			}
			ctx, done := context.WithTimeout(r.Context(), time.Duration(timeout*float64(time.Second)))
			defer done()
			body, ok := l.poll(ctx, lease)
			if !l.bound(lease) {
				writeJSON(w, 409, failure("owner changed"))
				return
			}
			if !ok {
				w.WriteHeader(204)
				return
			}
			body["remaining_ms"] = l.remaining(body["id"].(string))
			body["version"] = 1
			body["lease"] = lease
			writeJSON(w, 200, body)
		case "GET status":
			body, err := commandStates(l, r)
			if err != nil {
				writeJSON(w, 400, failure(err.Error()))
				return
			}
			writeJSON(w, 200, body)
		case "POST release":
			if !l.release(lease) {
				writeJSON(w, 409, failure("owner changed"))
				return
			}
			writeJSON(w, 200, object{"version": 1, "released": true})
		default:
			w.WriteHeader(405)
		}
	})
}
