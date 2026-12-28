package rdpdesktop

import (
	"os"
	"testing"
	"time"
)

func TestSampleFormControls(t *testing.T) {
	if os.Getenv("TOOLKIT_TEST_SAMPLE") != "1" {
		t.Skip("visible form owned by this test only")
	}
	f, why := OpenTestForm(func() bool { return true })
	if f == nil {
		t.Fatal(why)
	}
	defer func() {
		f.Close()
		select {
		case <-f.done:
		case <-time.After(3 * time.Second):
			t.Error("close timeout")
		}
	}()
	// A visible window may still be in the background. Wait for the operator
	// to activate this fixture. An unsupported method cannot change controls.
	deadline := time.Now().Add(45 * time.Second)
	for {
		why := f.Apply("check_only", func() bool { return true })
		if why == "user_required" {
			break
		}
		if (why != "form_inactive" && why != "foreground_unavailable") || time.Now().After(deadline) {
			t.Fatal("activate the local test form", why)
		}
		time.Sleep(150 * time.Millisecond)
	}
	for _, test := range []struct {
		method, want string
		allowed      bool
	}{
		{"fill_test_field", "user_required", false},
		{"password", "user_required", true},
		{"select_test_item", "", true},
		{"select_test_item", "context_changed", true},
		{"fill_test_field", "", true},
		{"fill_test_field", "context_changed", true},
	} {
		if got := f.Apply(test.method, func() bool { return test.allowed }); got != test.want {
			t.Fatalf("%s: %q expected %q", test.method, got, test.want)
		}
	}
}
