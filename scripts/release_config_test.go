package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type workflow struct {
	Jobs map[string]job `yaml:"jobs"`
}

type job struct {
	Steps []step `yaml:"steps"`
}

type step struct {
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

// readYAML decodes the file at path, relative to the repository root, into v.
func readYAML(t *testing.T, path string, v any) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", path))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, v); err != nil {
		t.Fatalf("failed to parse %q: %v", path, err)
	}
}

func TestSharedTagsStep(t *testing.T) {
	var release workflow
	readYAML(t, ".github/workflows/releasing.yaml", &release)

	var move step
	for _, s := range release.Jobs["shared-tags"].Steps {
		if s.Name == "Move shared tags" {
			move = s
		}
	}
	if move.Run == "" {
		t.Fatal(`releasing.yaml has no "Move shared tags" step in the shared-tags job`)
	}

	scripts, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}

	const image = "ghcr.io/patrickdappollonio/docker-http-server"
	tests := []struct {
		name      string
		gitFails  bool
		wantFail  bool
		wantCalls []string
	}{
		{name: "moves the shared tags of the newest release", wantCalls: []string{
			"buildx imagetools create --tag " + image + ":latest " + image + ":v1.0.0",
			"buildx imagetools create --tag " + image + ":v1 " + image + ":v1.0.0",
		}},
		{name: "fails when the tags cannot be listed", gitFails: true, wantFail: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := repoWith(t, "v1.0.0")
			if err := os.Symlink(scripts, filepath.Join(dir, "scripts")); err != nil {
				t.Fatal(err)
			}

			// docker cannot publish from a test, so a stand-in records its calls.
			bin := t.TempDir()
			calls := filepath.Join(bin, "calls")
			stub := "#!/bin/sh\necho \"$*\" >>\"" + calls + "\"\n"
			if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}

			// GitHub runs a step that names no shell with "bash -e".
			cmd := exec.Command("bash", "-e", "-c", move.Run)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"IMAGE="+move.Env["IMAGE"], "TAG=v1.0.0")
			if tt.gitFails {
				cmd.Env = append(cmd.Env, "GIT_DIR="+filepath.Join(bin, "missing"))
			}

			out, err := cmd.CombinedOutput()

			if failed := err != nil; failed != tt.wantFail {
				t.Errorf("step failed = %t (%v), want %t; output:\n%s", failed, err, tt.wantFail, out)
			}
			recorded, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			var got []string
			if len(recorded) > 0 {
				got = strings.Split(strings.TrimSpace(string(recorded)), "\n")
			}
			if !reflect.DeepEqual(got, tt.wantCalls) {
				t.Errorf("docker calls = %q, want %q", got, tt.wantCalls)
			}
		})
	}
}
