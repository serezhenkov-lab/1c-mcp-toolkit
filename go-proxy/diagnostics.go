package main

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"time"
)

var versionPattern = regexp.MustCompile("^[0-9]{1,4}(\\.[0-9]{1,6}){2,3}$")
var basePattern = regexp.MustCompile("^[\\pL\\pN_ .()\\-]{1,120}$")

func (l *lane) connectionHeader(raw string) {
	var conn object
	observed := false
	if len(raw) > 0 && len(raw) <= 1024 {
		data, e := base64.StdEncoding.DecodeString(raw)
		var parts object
		if e == nil && json.Unmarshal(data, &parts) == nil {
			if enabled, ok := parts["enabled"].(bool); ok {
				observed = !enabled
				version, _ := parts["platform_version"].(string)
				mode, _ := parts["approval_mode"].(string)
				if enabled && versionPattern.MatchString(version) && (mode == "ask" || mode == "deny" || mode == "session_allow") {
					var base any
					if b, ok := parts["base"].(string); ok && basePattern.MatchString(b) {
						base = b
					}
					conn = object{"mode": "proxy", "base": base, "platform_version": version, "approval_mode": mode}
					observed = true
				}
			}
		}
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.connection = conn
	l.observed = time.Time{}
	if observed {
		l.observed = time.Now()
	}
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
