package common

import (
	"errors"
	"testing"
)

func TestParseSize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    int64
		wantErr error
	}{
		{name: "zero bytes", input: "0", want: 0},
		{name: "single byte", input: "1", want: 1},
		{name: "plain bytes", input: "42", want: 42},
		{name: "uppercase B suffix", input: "100B", want: 100},
		{name: "lowercase b suffix", input: "100b", want: 100},
		{name: "leading trailing and inner spaces", input: "  100  b  ", want: 100},
		{name: "kilobytes uppercase", input: "1K", want: 1024},
		{name: "kilobytes lowercase", input: "2k", want: 2048},
		{name: "kilobytes with space", input: "1 K", want: 1024},
		{name: "megabytes uppercase", input: "5M", want: 5242880},
		{name: "megabytes lowercase", input: "2m", want: 2097152},
		{name: "gigabytes uppercase", input: "1G", want: 1073741824},
		{name: "gigabytes lowercase with space", input: "2 g", want: 2147483648},
		{name: "max int64 plain bytes", input: "9223372036854775807", want: 9223372036854775807},
		{name: "max int64 with B suffix", input: "9223372036854775807B", want: 9223372036854775807},
		{name: "largest valid gigabytes", input: "8589934591G", want: 9223372035781033984},
		{name: "overflow plain bytes by one", input: "9223372036854775808", wantErr: errSizeTooLarge},
		{name: "overflow many digits", input: "99999999999999999999999", wantErr: errSizeTooLarge},
		{name: "overflow gigabytes", input: "8589934592G", wantErr: errSizeTooLarge},
		{name: "overflow kilobytes", input: "9007199254740992K", wantErr: errSizeTooLarge},
		{name: "overflow megabytes", input: "8796093022208M", wantErr: errSizeTooLarge},
		{name: "empty string", input: "", wantErr: errInvalidSize},
		{name: "whitespace only", input: "   \t\n", wantErr: errInvalidSize},
		{name: "negative value", input: "-1", wantErr: errInvalidSize},
		{name: "explicit plus sign", input: "+1", wantErr: errInvalidSize},
		{name: "decimal number", input: "1.5M", wantErr: errInvalidSize},
		{name: "unsupported unit T", input: "10T", wantErr: errInvalidSize},
		{name: "unsupported two letter unit KB", input: "10KB", wantErr: errInvalidSize},
		{name: "unsupported two letter unit MB", input: "10MB", wantErr: errInvalidSize},
		{name: "letters only", input: "abc", wantErr: errInvalidSize},
		{name: "unit without number", input: "M", wantErr: errInvalidSize},
		{name: "unicode superscript digit", input: "²", wantErr: errInvalidSize},
		{name: "non-ASCII decimal digit", input: "٠", wantErr: errInvalidSize},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseSize(tc.input)

			if !errors.Is(err, tc.wantErr) {
				t.Errorf("ParseSize(%q) error = %v, want %v", tc.input, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ParseSize(%q) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}
