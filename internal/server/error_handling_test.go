package server

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-playground/validator/v10"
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

// Every field of Server has a mark, so the fields that a mistake would show
// are made up here.
func TestSettingIsSensitiveUnlessMarkedHarmless(t *testing.T) {
	type settings struct {
		Harmless   string `flagName:"harmless" sensitive:"false"`
		Secret     string `flagName:"secret" sensitive:"true"`
		Unmarked   string `flagName:"unmarked"`
		Misspelled string `flagName:"misspelled" sensitive:"no"`
	}

	tests := []struct {
		setting string
		want    bool
	}{
		{"harmless", false},
		{"secret", true},
		{"unmarked", true},
		{"misspelled", true},
		{"unheard-of", true},
	}

	for _, tt := range tests {
		t.Run(tt.setting, func(t *testing.T) {
			if got := markedSensitive(reflect.TypeFor[settings](), tt.setting); got != tt.want {
				t.Errorf("markedSensitive(%q) = %v, want %v", tt.setting, got, tt.want)
			}
		})
	}
}

func TestValidationErrorMinMaxMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  *ValidationError
		want string
	}{
		{
			name: "min validation reports lower bound",
			err:  &ValidationError{Field: "port", Tag: "min", Param: "1", Value: -1},
			want: `Parameter "port" is invalid: value must be bigger than or equal to 1 (for numbers) or at least 1 characters (for text)`,
		},
		{
			name: "max validation reports upper bound",
			err:  &ValidationError{Field: "title", Tag: "max", Param: "100", Value: "too-long"},
			want: `Parameter "title" is invalid: value must be less than or equal to 100 (for numbers) or at most 100 characters (for text)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.err.Error(); got != tt.want {
				t.Errorf("ValidationError.Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFieldToValidationErrorDropsSensitiveValue(t *testing.T) {
	t.Parallel()

	missingCSS := filepath.Join(t.TempDir(), "missing.css")
	s := &Server{
		Port:          5000,
		Path:          t.TempDir(),
		Username:      "admin",
		Password:      "hunter2",
		JWTSigningKey: "top-secret-key",
		CustomCSS:     missingCSS,
	}

	err := getValidator().Struct(s)
	var valErrs validator.ValidationErrors
	if !errors.As(err, &valErrs) {
		t.Fatalf("Struct() error = %v, want validator.ValidationErrors", err)
	}

	// ValidationError.Error() redacts via HarmlessValue, but callers may also
	// inspect or serialize ValidationError.Value directly, so sensitive values
	// are cleared at conversion time rather than retained on the struct.
	got := make(map[string]any, len(valErrs))
	for _, fieldErr := range valErrs {
		verr := FieldToValidationError(fieldErr)
		got[verr.Field] = verr.Value
	}

	for _, field := range []string{"username", "password", "jwt-key"} {
		val, ok := got[field]
		if !ok {
			t.Fatalf("missing validation error for %q in %v", field, got)
		}
		if val != nil {
			t.Errorf("FieldToValidationError(%q).Value = %v, want nil", field, val)
		}
	}

	if val, ok := got["custom-css-file"]; !ok || val != missingCSS {
		t.Errorf("FieldToValidationError(%q).Value = %v (present=%v), want %q", "custom-css-file", val, ok, missingCSS)
	}
}
