package server

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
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

func TestValidateConcurrent(t *testing.T) {
	dir := t.TempDir()
	start := make(chan struct{})

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			<-start
			for range 10 {
				valid := &Server{
					Port:        5000,
					Path:        dir,
					PathPrefix:  "/files/",
					ETagMaxSize: "5M",
					LogOutput:   io.Discard,
				}
				if err := valid.Validate(); err != nil {
					t.Errorf("Validate() on valid config = %v, want nil", err)
					return
				}

				invalid := &Server{
					Port:        0,
					Path:        dir,
					PathPrefix:  "bad",
					ETagMaxSize: "5M",
					LogOutput:   io.Discard,
				}
				err := invalid.Validate()
				var merr *MultiError
				if !errors.As(err, &merr) {
					t.Errorf("Validate() on invalid config = %v, want *MultiError", err)
					return
				}
				var fields []string
				for _, e := range merr.Errors {
					var verr *ValidationError
					if errors.As(e, &verr) {
						fields = append(fields, verr.Field)
					}
				}
				for _, want := range []string{"port", "pathprefix"} {
					if !slices.Contains(fields, want) {
						t.Errorf("Validate() invalid fields = %v, want %q", fields, want)
						return
					}
				}
			}
		})
	}

	close(start)
	wg.Wait()
}
