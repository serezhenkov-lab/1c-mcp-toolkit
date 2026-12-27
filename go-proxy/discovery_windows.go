package main

import (
	"maps"
	"slices"
	"sync"
	"time"
)

// Scope is independent of the web monitor. A missing setting restricts
// discovery to the MCP route. An explicit empty list disables enumeration.
type channelDirectory struct {
	router *sync.Mutex
	lanes  map[string]*lane
	scope  []string
}

func discoveryTool(name string) bool {
	return name == "get_channel_status" || name == "list_channels" || name == "request_clock_probe"
}

// The proxy version is independent of the optional distribution build set
// with -ldflags "-X main.proxyBuild=...".
var proxyBuild string

func describeProxy(row object) {
	row["proxy_version"] = proxyVersion
	if epfVersion.MatchString(proxyBuild) {
		row["proxy_build"] = proxyBuild
	}
	row["proxy_capabilities"] = []string{"list_channels", "get_channel_status", "registration", "connection_diagnostics", "presence", "clock_probe"}
}

func discoverySchema(name string, dvc bool) object {
	required := []string{"success", "version", "proxy_version", "proxy_capabilities"}
	props := object{"success": object{"type": "boolean", "const": true}, "version": object{"type": "integer"}, "proxy_version": object{"type": "string"}, "proxy_capabilities": object{"type": "array", "items": object{"type": "string"}}}
	objects := object{"type": "array", "items": object{"type": "object"}}
	if name == "list_channels" {
		required = append(required, "channel_count", "groups", "ungrouped")
		props["channel_count"] = object{"type": "integer", "minimum": 0}
		props["groups"] = object{"type": "array", "items": object{"type": "object", "required": []string{"database_id", "channels"}, "properties": object{"database_id": object{"type": "string"}, "channels": objects}}}
		props["ungrouped"] = objects
	} else {
		required = append(required, "channel", "transport", "instances", "session_count")
		props["channel"] = object{"type": "string"}
		props["instances"] = objects
		props["session_count"] = object{"type": []string{"integer", "null"}}
		if dvc {
			required = append(required, "link", "form_contact", "can_dispatch")
			props["transport"] = object{"const": "rdp_dvc"}
			props["link"] = object{"type": "string"}
			props["form_contact"] = object{"type": "object"}
			props["can_dispatch"] = object{"type": "boolean"}
		} else {
			required = append(required, "presence", "warnings")
			props["transport"] = object{"enum": []string{"file", "http"}}
			props["presence"] = object{"type": "object"}
			props["warnings"] = object{"type": "array", "items": object{"type": "string"}}
		}
	}
	success := object{"type": "object", "required": required, "properties": props}
	failure := object{"type": "object", "required": []string{"success", "error"}, "properties": object{"success": object{"const": false}, "error": object{"type": "string"}}}
	return object{"type": "object", "required": []string{"result"}, "properties": object{"result": object{"oneOf": []object{success, failure}}}}
}

func (d *channelDirectory) snapshot(selected *lane) map[string]*lane {
	if d == nil || d.scope == nil {
		return map[string]*lane{selected.name: selected}
	}
	d.router.Lock()
	defer d.router.Unlock()
	if len(d.scope) == 1 && d.scope[0] == "*" {
		return maps.Clone(d.lanes)
	}
	allowed := map[string]*lane{}
	for _, name := range d.scope {
		if l := d.lanes[name]; l != nil {
			allowed[name] = l
		}
	}
	return allowed
}

func (d *channelDirectory) list(selected *lane) object {
	routes := d.snapshot(selected)
	now := time.Now()
	grouped := map[string][]object{}
	ungrouped := []object{}
	count := 0
	for _, name := range slices.Sorted(maps.Keys(routes)) {
		row, db := routes[name].summary(now)
		if row == nil {
			continue
		}
		count++
		if db == "" {
			ungrouped = append(ungrouped, row)
		} else {
			grouped[db] = append(grouped[db], row)
		}
	}
	return directoryResponse(count, grouped, ungrouped)
}

func directoryResponse(count int, grouped map[string][]object, ungrouped []object) object {
	groups := []object{}
	for _, db := range slices.Sorted(maps.Keys(grouped)) {
		groups = append(groups, object{"database_id": db, "channels": grouped[db]})
	}
	out := object{"success": true, "version": 1, "channel_count": count, "groups": groups, "ungrouped": ungrouped}
	describeProxy(out)
	return out
}

func (l *lane) registrationLocked() string {
	switch {
	case l.registration.dynamic:
		return "dynamic"
	case l.fileChannel || l.configuredHTTP:
		return "configured"
	case !l.lastSeen.IsZero():
		return "legacy"
	default:
		return "unregistered"
	}
}

// Build the short view from an allowlist. Never copy a status response with
// command, receipt, connection or instance details into another route.
func (l *lane) summary(now time.Time) (object, string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	kind := l.registrationLocked()
	if l.retired || l.parked || l.host != nil || l.hostReleased || kind == "unregistered" || !l.registration.available(now) {
		return nil, ""
	}
	row := object{"name": l.name, "registration": kind, "dynamic": l.registration.dynamic, "transport": "http"}
	if l.fileChannel {
		row["transport"] = "file"
		row["admission"], _ = l.admissionLocked()
	}
	l.addPresenceLocked(row, now, false)
	return row, l.registration.database
}

func (l *lane) channelStatus() object {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.channelStatusLocked()
}

func (l *lane) channelStatusLocked() object {
	row := l.statusLocked()
	row["success"] = true
	if !l.fileChannel {
		row["transport"] = "http"
	}
	describeProxy(row)
	if l.fileChannel {
		row["proxy_capabilities"] = append(row["proxy_capabilities"].([]string), "request_clock_probe")
	}
	row["registration"] = l.registrationLocked()
	row["dynamic"] = l.registration.dynamic
	if db := l.registration.database; db != "" {
		row["database_id"] = db
	}
	// Report only the configured checks for this live registration. Calls
	// still have to prove the actual target and present their own credential.
	if d := l.httpDebug; d != nil && d.validLocked() && d.freshLocked() {
		row["debug_target_bound"] = true
		row["debug_profile_key_bound"] = d.profiles != nil
	} else if d := l.debugger; d != nil && d.profileConfig.ShareFileProfiles && d.profileLeaseLocked(false) != nil {
		row["debug_target_bound"] = true
		row["debug_profile_key_bound"] = d.profiles != nil
	}
	now := time.Now()
	l.addPresenceLocked(row, now, true)
	l.readinessLocked(row, now)
	if l.registration.database != "" {
		row["last_transport"] = row["transport"]
		row["current_transport"] = nil
		fresh := row["presence"].(object)["state"] == "fresh"
		if fresh && !l.retired && !l.parked {
			row["current_transport"] = row["transport"]
		}
		if l.pendingHTTP != "" && (l.findLocked(l.pendingHTTP) == nil || !fresh) {
			row["operation_id"] = l.pendingHTTP
		}
		row["reason"] = row["dispatch_reason"]
	}
	return row
}

type formReport struct {
	instance, build string
	version         int
	capabilities    []string
}

func httpFormReport(parts object, id string) formReport {
	var report formReport
	if canonical(id) {
		report.instance = id
	}
	build, _ := parts["build"].(string)
	if !epfVersion.MatchString(build) {
		return report
	}
	report.build = build
	if v, ok := parts["version"].(float64); ok && v >= 1 && v <= 65535 && v == float64(int(v)) {
		report.version = int(v)
	}
	if values, ok := parts["capabilities"].([]any); ok && len(values) <= 32 {
		report.capabilities = []string{}
		for _, v := range values {
			name, ok := v.(string)
			if !ok {
				report.capabilities = nil
				break
			}
			report.capabilities = append(report.capabilities, name)
		}
	}
	return report
}

// Do not echo arbitrary strings from the filesystem or a poll into MCP.
// Different build numbers alone say nothing about protocol support.
func (f formReport) describe(file bool) object {
	item := object{"compatibility": "unknown", "capabilities": []string{}}
	if f.instance != "" {
		item["instance"] = f.instance
	}
	if f.build != "" {
		item["epf_version"] = f.build
	}
	if f.version == 0 {
		return item
	}
	item["protocol_version"] = f.version
	if f.version != 1 {
		item["compatibility"] = "unsupported_protocol"
		return item
	}
	if f.capabilities == nil {
		return item
	}
	expected := []string{"registration", "connection_diagnostics"}
	if file {
		expected = append(expected, "presence")
	}
	present, missing := []string{}, []string{}
	for _, name := range expected {
		if slices.Contains(f.capabilities, name) {
			present = append(present, name)
		} else {
			missing = append(missing, name)
		}
	}
	if file && slices.Contains(f.capabilities, "clock_probe") {
		present = append(present, "clock_probe")
	}
	item["capabilities"] = present
	item["compatibility"] = "compatible"
	if len(missing) > 0 {
		item["compatibility"] = "not_advertised"
		item["missing_capabilities"] = missing
	}
	return item
}

// Caller holds lane.mutex. The file reader and HTTP registration supply local
// observation times. This never updates readiness, admission or the lease.
func (l *lane) addPresenceLocked(row object, now time.Time, detail bool) {
	ttl := registrationTTL
	if l.fileChannel {
		ttl = presenceTTL
	}
	instances := []object{}
	count := 0
	known := !l.fileChannel && l.registration.database != ""
	var latest time.Time
	var unknownVersion, missing, unsupported bool
	observe := func(report formReport, seen time.Time, state string, connection object) {
		if seen.After(latest) {
			latest = seen
		}
		age := max(now.Sub(seen), 0)
		fresh := age < ttl
		if fresh {
			count++
		}
		info := report.describe(l.fileChannel)
		if fresh {
			switch info["compatibility"] {
			case "unknown":
				unknownVersion = true
			case "not_advertised":
				missing = true
			case "unsupported_protocol":
				unsupported = true
			}
		}
		if detail {
			info["age_seconds"] = age.Seconds()
			info["fresh"] = fresh
			info["state"] = state
			if fresh && connection != nil {
				info["connection"] = connection
			}
			instances = append(instances, info)
		}
	}
	if l.fileChannel {
		forms := l.visibleFormsLocked()
		known = l.registration.route.owner != nil || len(forms) > 0
		for _, id := range slices.Sorted(maps.Keys(forms)) {
			f := forms[id]
			observe(formReport{id, f.Build, f.Version, f.Capabilities}, f.seen, f.State, f.Connection)
			if detail {
				instances[len(instances)-1]["clock"] = f.clockStatus(now)
			}
		}
	} else if known {
		forms := l.registration.forms
		for _, id := range slices.Sorted(maps.Keys(forms)) {
			f := forms[id]
			report := f.report
			report.instance = id
			observe(report, f.seen, "polling", nil)
		}
	} else if !l.lastSeen.IsZero() && l.httpReport.build != "" {
		// With registration disabled only the most recent poll is known.
		observe(l.httpReport, l.lastSeen, "polling", nil)
	}
	warnings := []string{}
	presence := object{"state": "unknown", "age_seconds": nil, "ttl_seconds": ttl.Seconds()}
	row["session_count"] = nil
	if known {
		row["session_count"] = count
	}
	if !latest.IsZero() {
		presence["age_seconds"] = max(now.Sub(latest), 0).Seconds()
	}
	switch {
	case count > 0:
		presence["state"] = "fresh"
	case !latest.IsZero():
		presence["state"] = "stale"
		warnings = append(warnings, "presence_stale")
	case known:
		presence["state"] = "absent"
	default:
		warnings = append(warnings, "presence_unknown")
	}
	if count > 1 {
		warnings = append(warnings, "duplicate_instances")
	}
	if unknownVersion || latest.IsZero() && !known {
		warnings = append(warnings, "compatibility_unknown")
	}
	if missing {
		warnings = append(warnings, "capability_not_advertised")
	}
	if unsupported {
		warnings = append(warnings, "unsupported_protocol")
	}
	row["presence"], row["warnings"] = presence, warnings
	if detail {
		row["instances"] = instances
	}
}
