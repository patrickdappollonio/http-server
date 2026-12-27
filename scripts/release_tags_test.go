package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// repoWith returns a throwaway git repository that holds the given tags.
func repoWith(t *testing.T, tags ...string) string {
	t.Helper()

	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "init")
	for _, tag := range tags {
		git("tag", tag)
	}
	return dir
}

// moved runs release-tags.sh for tag inside a repository that also holds the
// existing tags, and returns the shared tags it says to move.
func moved(t *testing.T, tag string, existing ...string) []string {
	t.Helper()

	script, err := filepath.Abs("release-tags.sh")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", script, tag)
	cmd.Dir = repoWith(t, append(existing, tag)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("release-tags.sh %s: %v", tag, err)
	}
	return strings.Fields(string(out))
}

func TestReleaseTags(t *testing.T) {
	tests := []struct {
		name     string
		tag      string
		existing []string
		want     []string
	}{
		{"first release", "v1.0.0", nil, []string{"latest", "v1"}},
		{"newest release", "v2.10.3", []string{"v2.9.9", "v1.4.0"}, []string{"latest", "v2"}},
		{"older patch of the newest major", "v2.9.9", []string{"v2.10.3"}, nil},
		{"older minor, compared as numbers", "v2.9.0", []string{"v2.10.0"}, nil},
		{"maintenance release of an old major", "v1.4.2", []string{"v1.4.1", "v2.0.0"}, []string{"v1"}},
		{"old release of an old major", "v1.3.0", []string{"v1.4.0", "v2.0.0"}, nil},
		{"re-run of the newest release", "v2.0.0", []string{"v1.9.0"}, []string{"latest", "v2"}},
		{"v1 release beside v10", "v1.2.0", []string{"v10.0.0"}, []string{"v1"}},
		{"pre-release alone", "v3.0.0-rc.1", []string{"v2.0.0"}, nil},
		{"pre-release of an old major", "v1.5.0-rc.1", []string{"v1.4.0", "v2.0.0"}, nil},
		{"pre-release tags do not block stable ones", "v2.0.1", []string{"v2.0.0", "v3.0.0-rc.1"}, []string{"latest", "v2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := moved(t, tt.tag, tt.existing...)
			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("releasing %s with %v present: moved %v, want %v", tt.tag, tt.existing, got, tt.want)
			}
		})
	}
}

func TestReleaseTagsFailsWhenTagsCannotBeListed(t *testing.T) {
	cmd := exec.Command("bash", "release-tags.sh", "v1.0.0")
	cmd.Env = append(os.Environ(), "GIT_DIR="+filepath.Join(t.TempDir(), "missing"))

	out, err := cmd.Output()

	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Errorf("release-tags.sh with a failing git: error = %v, output %q, want a non-zero exit", err, out)
	}
}
