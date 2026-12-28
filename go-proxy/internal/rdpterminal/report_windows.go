package rdpterminal

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"time"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
)

// Only the owner-edited reports array can change live. Other changes require
// reopening the service. A partial write never falls back to a stale catalog.
func (s *Service) currentPolicy() (Policy, bool) {
	var c Policy
	bts, e := rdpfiles.ReadReportPolicy(s.profile.Dir)
	if e != nil || rdplink.Decode(bytes.TrimPrefix(bts, []byte("\xef\xbb\xbf")), &c) != nil {
		return Policy{}, false
	}
	a, b := s.initial, c
	a.Reports, b.Reports = nil, nil
	return c, reflect.DeepEqual(a, b)
}
func (s *Service) samePolicy() bool { _, ok := s.currentPolicy(); return ok }
func (s *Service) catalog() ([]rdpreport.Descriptor, map[string]rdpreport.Definition, error) {
	c, ok := s.currentPolicy()
	if !ok || len(c.Reports) > 8 {
		return nil, nil, rdpreport.ErrCatalog
	}
	defs := map[string]rdpreport.Definition{}
	list := []rdpreport.Descriptor{}
	for _, d := range c.Reports {
		public, e := d.Compile()
		if e != nil {
			return nil, nil, e
		}
		if _, dup := defs[d.ID]; dup {
			return nil, nil, rdpreport.ErrCatalog
		}
		list = append(list, public)
		d.Descriptor = public
		defs[d.ID] = d
	}
	if err := s.log.PinReports(list); err != nil {
		return nil, nil, err
	}
	return list, defs, nil
}
func (s *Service) scenarioStatus(owner string, op rdpops.Operation) (json.RawMessage, error) {
	v, _, e := s.log.Report(owner, op.ID)
	r := Report{Operation: op}
	if e == nil && (op.State == rdpops.Succeeded) == (v.Steps == 3) {
		r.Scenario = &v
	}
	return json.Marshal(r)
}
func (s *Service) scenario(ctx context.Context, owner string, raw json.RawMessage, live func() bool) (json.RawMessage, error) {
	var a rdpreport.Invocation
	if rdplink.Decode(raw, &a) != nil || !rdpops.ValidID(a.ID) || !live() {
		return nil, rdplink.ErrDenied
	}
	q := a.Request
	if !rdpreport.ValidID(q.Task) || !rdpreport.ValidVersion(q.Version) {
		return nil, rdplink.ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	op, fresh, e := s.log.Reserve(owner, a.ID, "run_report", rdpops.Hash(owner, "report", q.Task), q.Fingerprint())
	if e != nil {
		return nil, e
	}
	if !fresh {
		if !s.samePolicy() || !live() {
			return nil, rdplink.ErrDenied
		}
		return s.scenarioStatus(owner, op)
	}
	result := rdpreport.Result{Version: q.Version}
	finish := func(state rdpops.State, reason string) (json.RawMessage, error) {
		result.Reason = reason
		if s.log.SaveReport(owner, a.ID, nil, result) != nil {
			return nil, rdpops.ErrJournal
		}
		updated, err := s.log.Update(owner, a.ID, state)
		if err != nil {
			return nil, err
		}
		return json.Marshal(Report{Operation: updated, Scenario: &result})
	}
	_, defs, e := s.catalog()
	d, found := defs[q.Task]
	if e != nil || !found || !d.Matches(q) {
		return finish(rdpops.Rejected, "unknown_task_version")
	}
	permitted := func() bool {
		if ctx.Err() != nil || !live() {
			return false
		}
		_, current, e := s.catalog()
		return e == nil && current[q.Task].Revision == d.Revision && live() && ctx.Err() == nil
	}
	if !permitted() {
		return finish(rdpops.Rejected, "access_changed")
	}
	data, e := s.files.ReportInput(d.Input, d.SHA)
	if e != nil {
		return finish(rdpops.Rejected, "report_input_changed")
	}
	result.Steps = 1
	if !permitted() {
		return finish(rdpops.Rejected, "access_changed")
	}
	content, r, e := rdpreport.Render(data, q)
	if e != nil {
		return finish(rdpops.Rejected, "invalid_report_data")
	}
	result.Steps, result.Runs = 2, 1
	if !permitted() {
		return finish(rdpops.Failed, "access_changed")
	}
	e = s.files.PublishReport(rdpfiles.WithGuard(ctx, permitted), a.ID, content)
	if e == rdpfiles.ErrInterrupted {
		return finish(rdpops.Failed, "access_changed")
	}
	if e != nil {
		return finish(rdpops.Failed, "report_output_failed")
	}
	result = r
	result.Steps = 3
	return finish(rdpops.Succeeded, "")
}
