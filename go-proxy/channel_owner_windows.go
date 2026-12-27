package main

import (
	"strings"
	"sync"
)

type routeTransport uint8

const (
	routeHTTP routeTransport = iota + 1
	routeFile
	routeDVC
)

// Both registrars use the same index. Never hold its lock during transport I/O.
type channelOwners struct {
	mu       sync.Mutex
	channels map[string]*channelOwner
}

type channelOwner struct {
	bound      bool
	mu         sync.Mutex
	binding    channelBinding
	generation uint64
	lastLocal  uint64 // last committed HTTP/file route generation, retained across DVC reconnects
	transport  routeTransport
	pending    *formLease
	forms      map[string]*formLease
	ended      map[string]struct{}
	draining   bool
	recovery   *formLease
}

type formLease struct {
	owner             *channelOwner
	generation        uint64
	transport         routeTransport
	instance, attempt string
}

// A server may outlive the lane in the SDK session cache. Compare the
// generation of the route, not one particular form within that generation.
type routeStamp struct {
	owner      *channelOwner
	generation uint64
	transport  routeTransport
}

func (f *formLease) stamp() routeStamp {
	return routeStamp{f.owner, f.generation, f.transport}
}

func (s routeStamp) current() bool {
	c := s.owner
	if c == nil {
		return true
	} // pre-registration legacy lane
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation == s.generation && c.transport == s.transport && !c.draining && len(c.forms) > 0
}

// Caller supplies an authorized binding, including its original spelling.
// A failed first registration must not permanently bind a database.
func (o *channelOwners) reserve(b channelBinding, via routeTransport, instance, attempt string) (*formLease, string) {
	return o.reserveAttempt(b, via, instance, attempt, false)
}

func (o *channelOwners) reserveAttempt(b channelBinding, via routeTransport, instance, attempt string, resume bool) (*formLease, string) {
	if b.name == "" || b.database == "" || instance == "" || attempt == "" || via < routeHTTP || via > routeDVC {
		return nil, "invalid_registration"
	}
	key := strings.ToLower(b.name)
	o.mu.Lock()
	if o.channels == nil {
		o.channels = make(map[string]*channelOwner)
	}
	c := o.channels[key]
	if c == nil {
		c = &channelOwner{forms: make(map[string]*formLease), ended: make(map[string]struct{})}
		o.channels[key] = c
	}
	o.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.binding.name != "" && (c.binding.name != b.name || c.binding.database != b.database) {
		return nil, "channel_conflict"
	}
	recovering := resume && via == routeDVC && c.draining && c.recovery != nil && c.recovery.instance == instance && c.recovery.attempt == attempt
	if _, ok := c.ended[attempt]; ok && !recovering {
		return nil, "stale_attempt"
	}
	// The original transport may reconnect to reconcile its own delivery.
	if c.draining && !(resume && via == routeDVC) || c.pending != nil || c.transport != 0 && c.transport != via {
		return nil, "channel_busy"
	}
	if f := c.forms[instance]; f != nil {
		if f.attempt == attempt {
			return f, ""
		}
		// A reconnect of the same instance supersedes its previous attempt
		// only on commit. DVC requires explicit session teardown.
		if via == routeDVC {
			return nil, "channel_busy"
		}
	}
	if via == routeDVC && len(c.forms) > 0 {
		return nil, "channel_busy"
	}
	if c.forms[instance] == nil && len(c.forms) >= maxRegistrations {
		return nil, "registration_limit"
	}
	for _, f := range c.forms {
		if f.attempt == attempt {
			return nil, "channel_conflict"
		}
	}
	if c.transport == 0 || c.draining {
		c.generation++
	}
	if c.binding.name == "" {
		c.binding = b
	}
	c.pending = &formLease{c, c.generation, via, instance, attempt}
	return c.pending, ""
}

func (f *formLease) commit() bool {
	c := f.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending != f {
		return c.forms[f.instance] == f
	}
	c.pending = nil
	c.transport = f.transport
	if f.transport == routeHTTP || f.transport == routeFile {
		c.lastLocal = f.generation
	}
	c.draining = false
	c.recovery = nil
	delete(c.ended, f.attempt)
	c.bound = true
	if old := c.forms[f.instance]; old != nil {
		c.ended[old.attempt] = struct{}{}
	}
	c.forms[f.instance] = f
	return true
}

func (f *formLease) rollback() {
	c := f.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending != f {
		return
	}
	c.pending = nil
	c.ended[f.attempt] = struct{}{}
	if !c.bound {
		c.binding = channelBinding{}
	}
}

func (f *formLease) current() bool {
	c := f.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.forms[f.instance] == f
}

// Stop admission on the last departure until outstanding deliveries are checked.
func (f *formLease) leave() {
	c := f.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forms[f.instance] != f {
		return
	}
	delete(c.forms, f.instance)
	c.ended[f.attempt] = struct{}{}
	if len(c.forms) == 0 {
		c.draining = true
		c.recovery = f
		if c.pending != nil {
			c.ended[c.pending.attempt] = struct{}{}
			c.pending = nil
		}
	}
}

func (c *channelOwner) reconciled(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.draining && c.generation == generation {
		c.draining = false
		c.recovery = nil
		c.transport = 0
	}
}
