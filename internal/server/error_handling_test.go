package server

import (
	"strings"
	"testing"
)

func TestValidationErrorShowsOnlyHarmlessValues(t *testing.T) {
	tests := []struct {
		name    string
		setting string
		value   any
		visible bool
	}{
		{"a path", "path", "sties-fake", true},
		{"a path with a space", "path", "sties-fake key", false},
		{"a setting that is not a path", "title", "sties-fake", false},
		{"a login", "password", "sties-fake", false},
		{"a setting without a mark", "unheard-of", "sties-fake", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := (&ValidationError{Field: tt.setting, Tag: "max", Param: "3", Value: tt.value}).Error()

			if got := strings.Contains(msg, "sties-fake"); got != tt.visible {
				t.Errorf("Error() = %q, shows the value = %v, want %v", msg, got, tt.visible)
			}
		})
	}
}
