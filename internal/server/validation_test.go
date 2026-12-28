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

// checkedLog is a log output that the rules for settings would turn down.
type checkedLog struct {
	Pending string `validate:"required"`
}

func (l *checkedLog) Write(p []byte) (int, error) { return len(p), nil }

// At a reload, requests write to the log while the new settings are checked, so
// a check that looks into the log output reads it as it changes.
func TestCheckingTheSettingsLeavesTheLogOutputAlone(t *testing.T) {
	s := &Server{Port: 5000, Path: t.TempDir(), ETagMaxSize: "5M", LogOutput: &checkedLog{}}

	if err := s.Validate(); err != nil {
		t.Errorf("Validate() looked for settings in the log output: %v", err)
	}
}
