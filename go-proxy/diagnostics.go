package main

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"time"
)

var versionPattern = regexp.MustCompile("^[0-9]{1,4}(\\.[0-9]{1,6}){2,3}$")
var basePattern = regexp.MustCompile("^[\\pL\\pN_ .()\\-]{1,120}$")

// Only these three optional fields can leave a connection report.
func validatedConnection(parts object) (object, bool) {
	enabled, ok := parts["enabled"].(bool)
	if !enabled {
		return nil, ok
	}
	version, _ := parts["platform_version"].(string)
	mode, _ := parts["approval_mode"].(string)
	if !versionPattern.MatchString(version) || (mode != "ask" && mode != "deny" && mode != "session_allow") {
		return nil, false
	}
	var base any
	if b, ok := parts["base"].(string); ok && basePattern.MatchString(b) {
		base = b
	}
	return object{"mode": "proxy", "base": base, "platform_version": version, "approval_mode": mode}, true
}

func (l *lane) connectionHeader(raw, instance, attempt string) bool {
	var parts object
	if len(raw) > 0 && len(raw) <= 4096 {
		if data, err := base64.StdEncoding.DecodeString(raw); err == nil && json.Unmarshal(data, &parts) != nil {
			parts = nil
		}
	}
	conn, observed := validatedConnection(parts)
	report := httpFormReport(parts, instance)
	l.mutex.Lock()
	defer l.mutex.Unlock()
	ref, _ := parts["details_ref"].(string)
	reuse := canonical(ref) && ref == attempt
	enabled, _ := parts["enabled"].(bool)
	mode, _ := parts["approval_mode"].(string)
	cache := parts["details_version"] == float64(1) && parts["form_attempt"] == attempt && canonical(attempt)
	if l.registration.database != "" {
		f, ok := l.registration.forms[instance]
		if !ok || f.attempt != attempt {
			return false
		}
		if reuse {
			if f.monitor.attempt != ref {
				return false
			}
			conn, observed = f.monitor.diagnostics(enabled, mode)
			report = f.report
			f.monitor.seen = time.Now()
		} else {
			f.monitor.update(conn, parts)
			if cache {
				f.monitor.attempt = attempt
			} else {
				f.monitor.attempt = ""
			}
		}
		f.report = report
		l.lastConnection.remember(f.monitor.seen, f.monitor.fields, report.build)
		l.registration.forms[instance] = f
	} else {
		if reuse {
			if l.httpReport.instance != instance || l.httpDetails.attempt != ref || l.httpDetails.fields == nil {
				return false
			}
			conn, observed = l.httpDetails.diagnostics(enabled, mode)
			report = l.httpReport
			l.httpDetails.seen = time.Now()
		} else {
			if l.httpReport.instance != report.instance || l.httpDetails.attempt != attempt || time.Since(l.httpDetails.seen) >= registrationTTL {
				l.httpDetails = formDetails{attempt: attempt}
				if canonical(instance) && canonical(attempt) {
					l.httpDetails.started = time.Now()
				}
			}
			l.httpDetails.update(conn, parts)
		}
		l.lastConnection.remember(l.httpDetails.seen, l.httpDetails.fields, report.build)
	}
	l.httpReport = report
	l.connection = conn
	l.observed = time.Time{}
	if observed {
		l.observed = time.Now()
	}
	return cache || reuse
}
func (l *lane) operationContext(execution string) object {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	data := object{"execution_context": execution}
	if l.connection != nil {
		data["diagnostics_enabled"] = true
		data["connection"] = l.connection
	}
	return data
}
func currentDiagnostics(out, config object) {
	result, _ := out["result"].(map[string]any)
	var duration, location, permission any
	code := out["error"]
	extra := object{}
	if result != nil {
		duration = result["execution_ms"]
		delete(result, "execution_ms")
		for _, k := range []string{"stack", "error_chain", "hidden_toolkit_frames"} {
			if v := result[k]; v != nil && result["success"] != true {
				extra[k] = v
			}
			delete(result, k)
		}
		if result["success"] == true {
			result["error"] = nil
		} else {
			location = result["error_location"]
			delete(result, "error_location")
			permission = result["output_permission"]
			delete(result, "output_permission")
			if code == nil {
				code = result["rejection_reason"]
			}
			if code == nil {
				code = result["execution_error"]
			}
			if code == nil {
				code = "execution_error_unclassified"
			}
			delete(result, "execution_error")
		}
	}
	if config["diagnostics_enabled"] != true {
		return
	}
	var source any
	switch code {
	case "application_error":
		source = "1c_application"
		if loc, ok := location.(map[string]any); ok && loc["category"] != "application_exception" {
			source = "1c_runtime"
		}
	case "platform_runtime_error":
		source = "1c_runtime"
	case "connection_lost":
		source = "connection"
	}
	d := object{"stage": out["status"], "code": code, "execution_context": config["execution_context"], "source": source, "messages_status": "unavailable", "messages_reason": "call_buffer_not_isolated"}
	for k, v := range extra {
		d[k] = v
	}
	if v := config["connection"]; v != nil {
		d["connection"] = v
	}
	if duration != nil && (out["status"] == "succeeded" || out["status"] == "failed") {
		d["execution_ms"] = duration
	}
	if permission != nil {
		d["permissions"] = object{"output": permission}
	}
	if location != nil {
		d["error_location"] = location
	}
	out["diagnostics"] = d
}
