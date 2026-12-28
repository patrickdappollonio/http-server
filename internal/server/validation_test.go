package server

import (
	"os"
	"strings"
	"testing"
)

// A file where the folder goes can't be listed by any user, the administrator
// included, unlike a folder without the permission to read it.
func TestServedFolderThatCannotBeReadIsNamedOnlyWhenHarmless(t *testing.T) {
	tests := []struct {
		name   string
		folder string
		shown  bool
	}{
		{"a harmless name", "sties-fake", true},
		{"a name that may hold a secret", "password=sties-fake", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			if err := os.WriteFile(tt.folder, []byte("fake text"), 0o644); err != nil {
				t.Fatal(err)
			}

			err := (&Server{Path: tt.folder}).validateServedFolder()
			if err == nil {
				t.Fatalf("validateServedFolder() accepted the file %q as the served folder", tt.folder)
			}

			if got := strings.Contains(err.Error(), "sties-fake"); got != tt.shown {
				t.Errorf("validateServedFolder() = %q, names the folder = %v, want %v", err, got, tt.shown)
			}
		})
	}
}
