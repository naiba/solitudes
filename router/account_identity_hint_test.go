package router

import "testing"

func TestMaskedLogin(t *testing.T) {
	for input, want := range map[string]string{"": "•••", "x": "•••", "青山": "•••", "  猫咪🐾 ": "猫•••🐾", "a.b": "a•••b", "172839": "1•••9"} {
		if got := maskedLogin(input); got != want {
			t.Errorf("masked login got %q want %q", got, want)
		}
	}
}
