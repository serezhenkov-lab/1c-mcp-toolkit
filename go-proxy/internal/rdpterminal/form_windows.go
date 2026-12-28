package rdpterminal

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"toolkit-proxy/internal/rdpdesktop"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

// Each grant names exactly one adapter, control and operation. There is no
// catch-all click or free-text endpoint, including through the report catalog.
type FormRequest struct {
	ID       string `json:"request_id"`
	Launch   string `json:"launch_id,omitempty"`
	Target   string `json:"target"`
	Expected string `json:"expected"`
}

func FormBinding(m string) (string, string) {
	switch m {
	case "open_test_form":
		return "test_form", "visible"
	case "select_test_item":
		return "test_form.choice", "second_selected"
	case "fill_test_field":
		return "test_form.note", "sample_present"
	case "type_test_digits":
		return "onec_fixture.second_value", "digits_confirmed"
	}
	return "", ""
}
func (q FormRequest) Valid(m string) bool {
	target, expected := FormBinding(m)
	return target != "" && q.Target == target && q.Expected == expected && rdpops.ValidID(q.ID) &&
		((m == "open_test_form" && q.Launch == "") || (m != "open_test_form" && rdpops.ValidID(q.Launch) && q.Launch != q.ID))
}
func (q FormRequest) Reserve(log *rdpops.Ledger, owner, m string) (rdpops.Operation, bool, error) {
	if !q.Valid(m) {
		return rdpops.Operation{}, false, rdpops.ErrInvalid
	}
	return log.Reserve(owner, q.ID, m, rdpops.Hash(owner, m, q.Launch), rdpops.Hash(m, q.Launch, q.Target, q.Expected))
}

type FormResult struct {
	Operation rdpops.Operation `json:"operation"`
	Reason    string           `json:"reason,omitempty"`
}
type boundForm interface {
	Closed() bool
	Close()
	Apply(string, func() bool) string
}
type formSession struct {
	mu        sync.Mutex
	owner, id string
	form      boundForm
}

func (f *formSession) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.form != nil {
		f.form.Close()
	}
}
func (f *formSession) run(owner, m string, q FormRequest, live func() bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !live() {
		return "user_required"
	}
	if m == "open_test_form" {
		if f.form != nil && !f.form.Closed() {
			return "form_busy"
		}
		w, why := rdpdesktop.OpenTestForm(live)
		if w == nil {
			return why
		}
		f.form, f.owner, f.id = w, owner, q.ID
		return ""
	}
	if f.form == nil || f.id != q.Launch || f.owner != owner || f.form.Closed() {
		return "launch_unavailable"
	}
	return f.form.Apply(m, live)
}

func (s *Service) formAction(owner, m string, b json.RawMessage, current func() bool) (json.RawMessage, error) {
	var q FormRequest
	if s.access.Mode != "development" || !s.access.Isolated || rdplink.Decode(b, &q) != nil || !q.Valid(m) || !current() {
		return nil, rdplink.ErrDenied
	}
	op, fresh, err := q.Reserve(s.log, owner, m)
	if err != nil {
		return nil, rdplink.ErrDenied
	}
	result := FormResult{Operation: op}
	if fresh {
		var unavailable atomic.Bool
		live := func() bool {
			if !current() {
				return false
			}
			if !rdplaunch.ScreenAvailable() {
				unavailable.Store(true)
				return false
			}
			return true
		}
		if m == "type_test_digits" {
			result.Reason = s.keyboard(owner, q, live)
		} else {
			result.Reason = s.form.run(owner, m, q, live)
		}
		// Never downgrade uncertainty after an effect to a safe rejection.
		if result.Reason == "user_required" && unavailable.Load() {
			result.Reason = "desktop_unavailable"
		}
		state := rdpops.Rejected
		switch result.Reason {
		case "":
			state = rdpops.Succeeded
		case "outcome_unknown":
			state = rdpops.Unknown
		}
		result.Operation, err = s.log.Update(owner, q.ID, state)
		if err != nil {
			return nil, rdplink.ErrDenied
		}
	}
	if !current() {
		return nil, rdplink.ErrDenied
	}
	return json.Marshal(result)
}

func (s *Service) keyboard(owner string, q FormRequest, live func() bool) string {
	r := s.runtime
	r.mu.Lock()
	j := r.jobs[owner+q.Launch]
	record, err := r.log.Get(owner, q.Launch)
	p, _ := j.process.(*rdplaunch.Process)
	r.mu.Unlock()
	if err != nil || record.Kind != "ensure_toolkit" || record.State != rdpops.Running ||
		j.owner != owner || j.id != q.Launch || p == nil || !r.cfg.TestOnly {
		return "launch_unavailable"
	}
	return p.TypeTestDigits(q.ID, live)
}
