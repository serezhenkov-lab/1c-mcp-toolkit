package rdpterminal

import "testing"

type countedForm struct {
	closed  bool
	actions int
}

func (f *countedForm) Closed() bool { return f.closed }
func (f *countedForm) Close()       { f.closed = true }
func (f *countedForm) Apply(_ string, live func() bool) string {
	if !live() {
		return "user_required"
	}
	f.actions++
	return ""
}

func TestFormOwnerAndLifetime(t *testing.T) {
	form := &countedForm{}
	s := formSession{owner: "paired", id: "active", form: form}
	for _, test := range []struct {
		owner, launch string
		live          bool
		want          string
	}{
		{"other", "active", true, "launch_unavailable"},
		{"paired", "old", true, "launch_unavailable"},
		{"paired", "active", false, "user_required"},
		{"paired", "active", true, ""},
	} {
		got := s.run(test.owner, "fill_test_field", FormRequest{Launch: test.launch}, func() bool { return test.live })
		if got != test.want {
			t.Fatal(got, test)
		}
	}
	s.close()
	if got := s.run("paired", "fill_test_field", FormRequest{Launch: "active"}, func() bool { return true }); got != "launch_unavailable" || form.actions != 1 {
		t.Fatal(got, form.actions)
	}
}
