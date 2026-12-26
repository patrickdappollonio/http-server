package server

import (
	"bytes"
	"fmt"
	"reflect"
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

	// Secret marks credentials, whose Value is left out
	Secret bool
}

// Error implements the error interface
func (v *ValidationError) Error() string {
	var humanMsg string
	switch v.Tag {
	case "max":
		humanMsg = fmt.Sprintf("value must be bigger than %s (for numbers) or longer than %s characters (for text)", v.Param, v.Param)
	case "min":
		humanMsg = fmt.Sprintf("value must be less than %s (for numbers) or smaller than %s characters (for text)", v.Param, v.Param)
	case "ispathprefix":
		humanMsg = "must start and end with a forward slash, and include within alphanumeric, dashes or underscores, or additional forward slashes"
	case "excluded_with":
		humanMsg = fmt.Sprintf("cannot be used in conjunction with %s", v.Param)
	default:
		humanMsg = fmt.Sprintf("%s: %s", v.Tag, v.Param)
	}

	if v.Secret {
		return fmt.Sprintf("Parameter %q is invalid: %s", v.Field, humanMsg)
	}

	switch v.Field {
	case "path", "pathprefix", "custom-css-file":
		if text, ok := v.Value.(string); ok && MayHoldSecret(text) {
			return fmt.Sprintf("Parameter %q is invalid: %s %s", v.Field, humanMsg, shown(v.Field, text))
		}
	}

	return fmt.Sprintf(
		"Parameter %q is invalid: %s (current value: \"%v\")",
		v.Field, humanMsg, v.Value,
	)
}

// FieldToValidationError converts a validator.FieldError from
// the validator v10 package to a local ValidationError
func FieldToValidationError(field validator.FieldError) *ValidationError {
	err := &ValidationError{
		Field:  field.Field(),
		Tag:    field.Tag(),
		Value:  field.Value(),
		Param:  field.Param(),
		Secret: isSecretField(field.StructField()),
	}

	// Don't keep what must not be shown
	if err.Secret {
		err.Value = nil
	}

	return err
}

// isSecretField reports whether a Server field is tagged as holding a secret
func isSecretField(name string) bool {
	f, ok := reflect.TypeOf(Server{}).FieldByName(name)

	return ok && f.Tag.Get("secret") == "true"
}

// MayHoldSecret reports whether a value given where a path goes can be a
// mistyped setting with its secret, which keeps it out of startup messages.
func MayHoldSecret(value string) bool {
	lower := strings.ToLower(value)

	return strings.Contains(value, "=") || strings.Contains(lower, "pass") || strings.Contains(lower, "jwt")
}

// shown returns the value of a setting that takes a path, quoted for a startup
// message, or a note in its place when the value may hold a secret.
func shown(setting, value string) string {
	if MayHoldSecret(value) {
		return fmt.Sprintf("(the %q value is not shown because it may hold a secret: it has an equals sign, \"pass\" or \"jwt\")", setting)
	}

	return strconv.Quote(value)
}
