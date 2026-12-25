package connectors

import (
	"testing"

	"baton/internal/settings"
)

// "Reviews from Telegram" is given to one chat, user and bot: a change of any of them takes it back.
func TestTelegramChangeTurnsReviewsOff(t *testing.T) {
	for name, tc := range map[string]struct {
		do func(r *Registry) error
		on bool
	}{
		"another user":      {do: func(r *Registry) error { return r.ConfigureAs("telegram", map[string]string{"user_id": "43"}, "x") }},
		"another chat":      {do: func(r *Registry) error { return r.ConfigureAs("telegram", map[string]string{"chat_id": "43"}, "x") }},
		"the same chat":     {do: func(r *Registry) error { return r.ConfigureAs("telegram", map[string]string{"chat_id": "42"}, "x") }, on: true},
		"the token removed": {do: func(r *Registry) error { _, err := r.RemoveSecret("telegram", "x"); return err }},
		"another bot's token": {do: func(r *Registry) error {
			_, err := r.SetSecret("telegram", "123456789:AAFakeTokenForTestsOnly_0123456789abcdef", "x")
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _, _ := newReg(t)
			if err := r.ConfigureAs("telegram", map[string]string{"chat_id": "42", "user_id": "42"}, "x"); err != nil {
				t.Fatal(err)
			}
			if err := settings.Set(r.DB, settings.KeyTelegramReviews, "true"); err != nil {
				t.Fatal(err)
			}
			if err := tc.do(r); err != nil {
				t.Fatal(err)
			}
			if got := settings.Bool(r.DB, settings.KeyTelegramReviews, false); got != tc.on {
				t.Fatalf("reviews on = %v, want %v", got, tc.on)
			}
		})
	}
}
