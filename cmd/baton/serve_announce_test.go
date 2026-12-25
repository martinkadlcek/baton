package main

import (
	"errors"
	"fmt"
	"testing"

	"baton/internal/telegram"
)

// The other channels get a message with buttons once, whatever Telegram does; when nothing reached Telegram the
// informer's plain send covers them.
func TestAnnouncer(t *testing.T) {
	timeout, down := errors.New("timeout"), fmt.Errorf("%w: refused", telegram.ErrNotDelivered)
	for name, tc := range map[string]struct {
		errs []error
		want int
	}{
		"sent":               {[]error{nil}, 1},
		"unclear, then sent": {[]error{timeout, timeout, nil}, 1},
		"unreachable":        {[]error{down}, 0},
		"unclear, unreachable, then the same text again": {[]error{timeout, down, nil}, 2},
		"the same text later again":                      {[]error{nil, nil}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			others, i := 0, 0
			send := announcer(func(string, *telegram.Markup) error { i++; return tc.errs[i-1] }, func(string) { others++ })
			for _, want := range tc.errs {
				if err := send("x", nil); !errors.Is(err, want) {
					t.Fatalf("err = %v, want %v", err, want)
				}
			}
			if others != tc.want {
				t.Fatalf("others got %d messages, want %d", others, tc.want)
			}
		})
	}
}
