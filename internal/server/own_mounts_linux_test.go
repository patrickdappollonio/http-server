package server

import (
	"os"
	"os/exec"
	"regexp"
	"testing"
)

// A test that needs mounts of its own finds out only in the second process that
// the system lacks something. Whoever reads the results of the first one must
// see that the test, or a part of it, did not run.
func TestSkippedInAProcessWithItsOwnMountsIsReportedAsSkipped(t *testing.T) {
	const lacking = "HTTP_SERVER_TEST_LACKING"
	name := t.Name()

	switch os.Getenv(lacking) {
	case "everything":
		if inOwnMounts(t) {
			t.Skip("nothing of this runs here")
		}
		return
	case "a part":
		if inOwnMounts(t) {
			t.Run("one part", func(*testing.T) {})
			t.Run("another part", func(t *testing.T) { t.Skip("this part does not run here") })
		}
		return
	}

	// Skips this test where no process can have mounts of its own.
	if inOwnMounts(t) {
		return
	}

	for _, tt := range []struct{ lacks, want string }{
		{lacks: "everything", want: `(?m)^--- SKIP: ` + name + ` `},
		{lacks: "a part", want: `(?m)^--- PASS: ` + name + ` (.*\n)*    --- SKIP: ` + name + `/another_part `},
	} {
		t.Run(tt.lacks, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^"+name+"$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), lacking+"="+tt.lacks)
			out, err := cmd.CombinedOutput()
			if err != nil || !regexp.MustCompile(tt.want).Match(out) {
				t.Errorf("a test that lacks %s ended with %v and\n%s\nwant a line that matches %q", tt.lacks, err, out, tt.want)
			}
		})
	}
}
