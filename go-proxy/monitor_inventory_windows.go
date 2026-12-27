package main

import (
	"context"
	"time"
)

// Only registered names and validated versions cross the history queue.
// Ready is the last observation of dispatch capacity, not proof of execution.
type catalogObservation struct {
	toolPublication
	Version, Build, EPF string
	Ready               *bool
	Listed              bool
}

// A protected endpoint resumes its DVC catalog as soon as its last local
// lease ends, even before a DVC form connects. Use only an already verified
// journal link. This does not grant visibility or change the router.
func (m *proxyMonitor) observationSource(name string) (channelInfo, bool) {
	c, ok := m.visible()[name]
	if !ok || c.obsolete {
		return channelInfo{}, false
	}
	if r := c.linkedDVC; r != nil && c.linkedKey != "" && !r.h.owners.localActive(name) {
		c.dvc, c.historyKey, c.Connection = r, c.linkedKey, "rdp_dvc"
	}
	return c, true
}

func (m *proxyMonitor) publishCatalog(name string, route *dvcRoute, o catalogObservation) {
	if m == nil || m.history == nil || m.history.db == nil {
		return
	}
	c, ok := m.observationSource(name)
	if !ok || c.dvc != route {
		return
	}
	o.Version = proxyVersion
	if epfVersion.MatchString(proxyBuild) {
		o.Build = proxyBuild
	}
	if !epfVersion.MatchString(o.EPF) {
		o.EPF = ""
	}
	m.history.enqueue(callEvent{Channel: name, sourceKey: c.storageKey(name), Stage: "catalog", catalog: &o})
}

// No router, journal, filesystem or database access under the lane lock.
func (l *lane) publishLocked(listed bool) {
	if l.monitor == nil || l.retired || l.parked {
		return
	}
	row := object{}
	o := catalogObservation{toolPublication: l.publicationLocked(), Listed: listed}
	if l.describeRegistrationLocked(row, time.Now()) {
		ready := row["can_dispatch"] == true
		o.Ready = &ready
		versions, _ := row["epf_versions"].([]string)
		if len(versions) == 1 && row["unknown_build"] == nil && o.Mode != "host" {
			o.EPF = versions[0]
		}
	} else {
		o.Ready = new(bool)
	}
	l.monitor.publishCatalog(l.name, nil, o)
}

func (r *dvcRoute) publishLocked(listed bool) {
	ready := r.ready && !r.occupied.Load()
	o := catalogObservation{toolPublication: r.publicationLocked(), Listed: listed, Ready: &ready}
	if r.active != nil {
		o.EPF, _ = r.active.monitorFields["epf_version"].(string)
	}
	r.h.monitor.publishCatalog(r.name, r, o)
}

// Registration and tools/list publish immediately. Observe changes in the
// executor independently, including on routes with no tool calls.
func (m *proxyMonitor) sampleCatalogs(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for name := range m.visible() {
				c, ok := m.observationSource(name)
				if !ok {
					continue
				}
				if r := c.dvc; r != nil {
					r.mu.Lock()
					r.publishLocked(false)
					r.mu.Unlock()
				} else if l := m.lookup(name); l != nil {
					l.mutex.Lock()
					l.publishLocked(false)
					l.mutex.Unlock()
				}
			}
		}
	}
}
