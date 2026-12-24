package main

import (
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"time"
)

// Addresses are available only in channel details and explicit get_channel_status.
type formDetails struct {
	started, seen time.Time
	attempt       string
	fields        object
}

var configTitle = regexp.MustCompile(`^[\pL\pN_ .,()\-]{1,120}$`)

type lastConnection struct {
	at     time.Time
	fields object
}

func (c *lastConnection) remember(at time.Time, fields object, build string) {
	if !at.After(c.at) || len(fields) == 0 {
		return
	}
	c.at = at
	c.fields = maps.Clone(fields)
	c.fields["last_seen_at"] = at.UTC()
	if epfVersion.MatchString(build) {
		c.fields["epf_version"] = build
	}
}

var clientHost = regexp.MustCompile(`^[\pL\pN_\-][\pL\pN_.\-]{0,62}$`)

func (f *formDetails) update(conn, raw object) {
	if f.seen.IsZero() && raw["continued"] == true {
		f.started = time.Time{}
	}
	f.seen = time.Now()
	f.fields = nil
	if conn == nil && raw["details_version"] != float64(1) {
		return
	}
	out := object{}
	if v, ok := raw["platform_version"].(string); ok && versionPattern.MatchString(v) {
		out["platform_version"] = v
	}
	if b, ok := raw["base"].(string); ok && basePattern.MatchString(b) {
		out["base"] = b
	}
	f.fields = out
	if raw["details_version"] != float64(1) {
		return
	}
	if name, ok := raw["configuration"].(string); ok && configTitle.MatchString(name) {
		out["configuration"] = name
	}
	if v, ok := raw["release"].(string); ok && versionPattern.MatchString(v) {
		out["release"] = v
	}
	if raw["share_host"] != true {
		return
	}
	if host, ok := raw["client_host"].(string); ok && clientHost.MatchString(host) {
		out["client_host"] = host
	}
	if items, ok := raw["client_ips"].([]any); ok && len(items) <= 8 {
		var ips []string
		for _, v := range items {
			s, _ := v.(string)
			ip, err := netip.ParseAddr(s)
			if err == nil && ip.Zone() == "" && ip.Unmap().IsGlobalUnicast() && !slices.Contains(ips, ip.Unmap().String()) {
				ips = append(ips, ip.Unmap().String())
			}
		}
		if len(ips) > 0 {
			out["client_ips"] = ips
		}
	}
}

func (f formDetails) diagnostics(enabled bool, mode string) (object, bool) {
	return validatedConnection(object{"enabled": enabled, "approval_mode": mode, "base": f.fields["base"], "platform_version": f.fields["platform_version"]})
}

func registrationTime(row object, start, now time.Time) {
	if !start.IsZero() && !start.After(now) {
		row["registered_at"] = start.UTC()
		row["connected_seconds"] = int64(now.Sub(start) / time.Second)
	}
}
