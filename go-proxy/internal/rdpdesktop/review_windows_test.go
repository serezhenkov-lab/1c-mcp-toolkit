package rdpdesktop

import (
	"strings"
	"testing"
)

func TestExplicitReview(t *testing.T) {
	for _, mode := range []string{"confirmed", "no_selection", "denied", "stale_session", "lost_trust", "already_changed"} {
		t.Run(mode, func(t *testing.T) {
			writes := 0
			ui := &tray{ctx: t.Context(), controls: controls{emit: func(Event) {}}}
			const wanted = "0194f073-1234-7134-9abc-123456789012"
			ui.reviews = func() ([]ReviewChoice, error) {
				return []ReviewChoice{
					{ID: "first", Kind: "start_1c", Confirm: func() error { t.Fatal("confirmed wrong row"); return nil }},
					{ID: wanted, Kind: "run_task", Confirm: func() error {
						if mode == "already_changed" {
							return ErrAlreadyRunning
						}
						writes++
						return nil
					}},
				}, nil
			}
			prompts := 0
			msg := ui.review(func(items []item) Event {
				if len(items) != 2 || !strings.Contains(items[1].text, wanted) || !strings.Contains(items[1].text, "задания") {
					t.Fatal("selection is ambiguous")
				}
				if mode == "no_selection" {
					return 0
				}
				return items[1].id
			}, func(prompt string) bool {
				prompts++
				for _, part := range []string{wanted, "Выполнение задания", "вручную", "новый запрос", "повторить"} {
					if !strings.Contains(prompt, part) {
						t.Fatal("incomplete confirmation")
					}
				}
				switch mode {
				case "denied":
					return false
				case "stale_session":
					ui.send(Disconnected)
					ui.send(Reconnected)
				case "lost_trust":
					ui.send(Revoke)
				}
				return true
			})
			if mode == "confirmed" {
				if writes != 1 || prompts != 1 || !strings.Contains(msg, wanted) {
					t.Fatal("missing confirmation")
				}
			} else if writes != 0 || mode == "no_selection" && prompts != 0 {
				t.Fatal("unexpected state change")
			}
		})
	}
}
