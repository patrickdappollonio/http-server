package server

import (
	"bytes"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-playground/validator/v10"
)

var _ error = &MultiError{}

// MultiError is a collection of errors
type MultiError struct {
	Errors []error
}

// Append adds an error to the collection
func (m *MultiError) Append(err error) {
	m.Errors = append(m.Errors, err)
}

// Error implements the error interface
func (m *MultiError) Error() string {
	// Handle not having any error
	if len(m.Errors) == 0 {
		return ""
	}

	// For a single error, return the error lowercasing
	// its first letter
	if len(m.Errors) == 1 {
		s := m.Errors[0].Error()
		s = string(unicode.ToLower(rune(s[0]))) + s[1:]
		return s
	}

	var b bytes.Buffer

	for pos, err := range m.Errors {
		b.WriteString("  - " + err.Error())

		if pos != len(m.Errors)-1 {
			b.WriteString("\n")
		}
	}

	return "multiple errors occurred:\n" + b.String()
}

// ValidationError is an error validating a flag value
type ValidationError struct {
	Field string
	Tag   string
	Value interface{}
	Param string
}

// Error implements the error interface
func (v *ValidationError) Error() string {
	var humanMsg string
	switch v.Tag {
	case "max":
		humanMsg = fmt.Sprintf("value must be less than or equal to %s (for numbers) or at most %s characters (for text)", v.Param, v.Param)
	case "min":
		humanMsg = fmt.Sprintf("value must be bigger than or equal to %s (for numbers) or at least %s characters (for text)", v.Param, v.Param)
	case "ispathprefix":
		humanMsg = "must start and end with a forward slash, and include within alphanumeric, dashes or underscores, or additional forward slashes"
	case "httpstatus":
		humanMsg = "must be a known HTTP status code"
	case "excluded_with":
		humanMsg = fmt.Sprintf("cannot be used in conjunction with %s", v.Param)
	default:
		humanMsg = fmt.Sprintf("%s: %s", v.Tag, v.Param)
	}

	msg := fmt.Sprintf("Parameter %q is invalid: %s", v.Field, humanMsg)
	if value, ok := HarmlessValue(v.Field, fmt.Sprint(v.Value)); ok {
		msg += fmt.Sprintf(" (current value: %s)", value)
	}

	return msg
}

// FieldToValidationError converts a validator.FieldError from
// the validator v10 package to a local ValidationError
func FieldToValidationError(field validator.FieldError) *ValidationError {
	err := &ValidationError{
		Field: field.Field(),
		Tag:   field.Tag(),
		Value: field.Value(),
		Param: field.Param(),
	}

	// Don't keep what must not be shown
	if isSensitive(err.Field) {
		err.Value = nil
	}

	return err
}

// SettingError is a startup error about the value given for a setting, named as
// its flag. The message shows the value only when it is harmless.
type SettingError struct {
	Setting     string
	Value       string
	Source      string // where the value was read from, when known
	Problem     string // what is wrong with the value, without the value
	Other       string // another setting whose value Problem mentions, if any
	OtherSource string // where the value of Other was read from, when known
}

// Error implements the error interface
func (e *SettingError) Error() string {
	var from string
	if e.Source != "" {
		from = ", read from " + e.Source + ","
	}

	problem := e.Problem
	if e.OtherSource != "" {
		problem += fmt.Sprintf(" (the %q setting was read from %s)", e.Other, e.OtherSource)
	}

	if quoted, ok := HarmlessValue(e.Setting, e.Value); ok {
		return fmt.Sprintf("the value %s of the %q setting%s cannot be used: %s", quoted, e.Setting, from, problem)
	}

	return fmt.Sprintf("the value of the %q setting%s cannot be used, and is not shown because it may hold a secret: %s", e.Setting, from, problem)
}

// isSensitive reports whether a setting, named as its flag, keeps its value out
// of startup errors. All do, but for those with a Server field that says otherwise.
func isSensitive(setting string) bool {
	return markedSensitive(reflect.TypeFor[Server](), setting)
}

// markedSensitive is isSensitive for the settings that the fields of a struct type describe.
func markedSensitive(settings reflect.Type, setting string) bool {
	for _, field := range reflect.VisibleFields(settings) {
		if field.Tag.Get("flagName") == setting {
			return field.Tag.Get("sensitive") != "false"
		}
	}

	return true
}

// HarmlessValue returns the value of a setting, named as its flag, quoted for a
// startup error, or false when the value may hold a secret and can't be shown.
func HarmlessValue(setting, value string) (string, bool) {
	if isSensitive(setting) || MayHoldSecret(value) {
		return "", false
	}

	return strconv.Quote(value), true
}

// reWindowsDrive matches the drive a Windows path starts with.
var reWindowsDrive = regexp.MustCompile(`^[A-Za-z]:`)

// MayHoldSecret reports whether a value given where a path goes can be a mistyped
// setting with its secret, or be joined to one from the next line of the settings file.
func MayHoldSecret(value string) bool {
	lower := strings.ToLower(value)

	return strings.ContainsFunc(value, unicode.IsSpace) ||
		strings.ContainsAny(reWindowsDrive.ReplaceAllString(value, ""), "=:") ||
		strings.Contains(lower, "pass") || strings.Contains(lower, "jwt")
}

// shown returns the value of a setting for a startup error, or a note in its
// place when it can't be shown.
func shown(setting, value string) string {
	if quoted, ok := HarmlessValue(setting, value); ok {
		return quoted
	}

	return fmt.Sprintf("(the %q value is not shown because it may hold a secret: it has a space, an equals sign, a colon, \"pass\" or \"jwt\")", setting)
}
