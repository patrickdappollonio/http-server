package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// scriptPath returns the path of release-tags.sh. Go reuses an earlier test
// result unless a file the test itself looked at, not just bash, has changed.
func scriptPath(t *testing.T) string {
	t.Helper()

	path, err := filepath.Abs("release-tags.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	return path
}

// moved runs release-tags.sh for tag inside a repository that also holds the
// existing tags, and returns the shared tags it says to move and the lines it
// writes to stderr.
func moved(t *testing.T, tag string, existing ...string) (tags, notes []string) {
	t.Helper()

	cmd := exec.Command("bash", scriptPath(t), tag)
	cmd.Dir = repoWith(t, append(existing, tag)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("release-tags.sh %s: %v\n%s", tag, err, stderr.String())
	}
	return strings.Fields(string(out)), slices.Collect(strings.Lines(stderr.String()))
}

func TestReleaseTags(t *testing.T) {
	tests := []struct {
		name     string
		tag      string
		existing []string
		want     []string
		// heldBy maps each shared tag that stays to the version that stderr
		// must name for it.
		heldBy     map[string]string
		preRelease bool
	}{
		{name: "first release", tag: "v1.0.0", want: []string{"latest", "v1"}},
		{name: "newest release", tag: "v2.10.3", existing: []string{"v2.9.9", "v1.4.0"}, want: []string{"latest", "v2"}},
		{
			name: "older patch of the newest major", tag: "v2.9.9", existing: []string{"v2.10.3"},
			heldBy: map[string]string{"latest": "v2.10.3", "v2": "v2.10.3"},
		},
		{
			name: "older minor, compared as numbers", tag: "v2.9.0", existing: []string{"v2.10.0"},
			heldBy: map[string]string{"latest": "v2.10.0", "v2": "v2.10.0"},
		},
		{
			name: "maintenance release of an old major", tag: "v1.4.2", existing: []string{"v1.4.1", "v2.0.0"},
			want: []string{"v1"}, heldBy: map[string]string{"latest": "v2.0.0"},
		},
		{
			name: "old release of an old major", tag: "v1.3.0", existing: []string{"v1.4.0", "v2.0.0"},
			heldBy: map[string]string{"latest": "v2.0.0", "v1": "v1.4.0"},
		},
		{name: "re-run of the newest release", tag: "v2.0.0", existing: []string{"v1.9.0"}, want: []string{"latest", "v2"}},
		{
			name: "v1 release beside v10", tag: "v1.2.0", existing: []string{"v10.0.0"},
			want: []string{"v1"}, heldBy: map[string]string{"latest": "v10.0.0"},
		},
		{name: "pre-release alone", tag: "v3.0.0-rc.1", existing: []string{"v2.0.0"}, preRelease: true},
		{name: "pre-release of an old major", tag: "v1.5.0-rc.1", existing: []string{"v1.4.0", "v2.0.0"}, preRelease: true},
		{name: "pre-release tags do not block stable ones", tag: "v2.0.1", existing: []string{"v2.0.0", "v3.0.0-rc.1"}, want: []string{"latest", "v2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, notes := moved(t, tt.tag, tt.existing...)

			if !slices.Equal(got, tt.want) {
				t.Errorf("releasing %s with %v present: moved %v, want %v", tt.tag, tt.existing, got, tt.want)
			}
			if tt.preRelease {
				if !strings.Contains(strings.Join(notes, ""), "pre-releases never move") {
					t.Errorf("releasing %s: stderr = %q, want it to say pre-releases never move the shared tags", tt.tag, notes)
				}
				return
			}
			if len(notes) != len(tt.heldBy) {
				t.Errorf("releasing %s: stderr = %q, want one line for each of %v", tt.tag, notes, tt.heldBy)
			}
			for name, holder := range tt.heldBy {
				explained := slices.ContainsFunc(notes, func(line string) bool {
					words := strings.Fields(line)
					return len(words) > 0 && words[0] == name && slices.Contains(words, holder)
				})
				if !explained {
					t.Errorf("releasing %s: stderr = %q, want a line saying %s holds %s", tt.tag, notes, holder, name)
				}
			}
		})
	}
}

func TestReleaseTagsFailsWhenTagsCannotBeListed(t *testing.T) {
	cmd := exec.Command("bash", scriptPath(t), "v1.0.0")
	cmd.Env = append(os.Environ(), "GIT_DIR="+filepath.Join(t.TempDir(), "missing"))

	out, err := cmd.Output()

	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Errorf("release-tags.sh with a failing git: error = %v, output %q, want a non-zero exit", err, out)
	}
}
