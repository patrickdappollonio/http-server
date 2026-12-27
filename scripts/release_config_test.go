package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"text/template"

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

const image = "ghcr.io/patrickdappollonio/docker-http-server"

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

// sharedTagsStep returns the release workflow step that moves the shared tags.
func sharedTagsStep(t *testing.T) step {
	t.Helper()

	var release workflow
	readYAML(t, ".github/workflows/releasing.yaml", &release)

	for _, s := range release.Jobs["shared-tags"].Steps {
		if s.Name == "Move shared tags" {
			return s
		}
	}
	t.Fatal(`releasing.yaml has no "Move shared tags" step in the shared-tags job`)
	return step{}
}

func TestSharedTagsStep(t *testing.T) {
	move := sharedTagsStep(t)

	scripts, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}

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

func TestPublishedImageName(t *testing.T) {
	var goreleaser struct {
		Manifests []struct {
			NameTemplate string `yaml:"name_template"`
		} `yaml:"docker_manifests"`
	}
	readYAML(t, ".goreleaser.yml", &goreleaser)

	// The shared tags are copied from IMAGE:TAG, so each release must publish
	// that name and no other release's.
	published := sharedTagsStep(t).Env["IMAGE"]

	tests := []struct {
		name string
		tag  string
		// version and rawVersion are what GoReleaser derives from the tag.
		version    string
		rawVersion string
		want       string
	}{
		{"final release", "v1.2.0", "1.2.0", "1.2.0", image + ":v1.2.0"},
		{"pre-release leaves the final version's image alone", "v1.2.0-rc.1", "1.2.0-rc.1", "1.2.0", image + ":v1.2.0-rc.1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// GoReleaser cannot run here; its name templates are Go templates.
			fields := map[string]string{"Tag": tt.tag, "Version": tt.version, "RawVersion": tt.rawVersion}

			var names []string
			for _, m := range goreleaser.Manifests {
				tmpl, err := template.New("name").Option("missingkey=error").Parse(m.NameTemplate)
				if err != nil {
					t.Fatalf("failed to parse name template %q: %v", m.NameTemplate, err)
				}
				var name strings.Builder
				if err := tmpl.Execute(&name, fields); err != nil {
					t.Fatalf("failed to render name template %q: %v", m.NameTemplate, err)
				}
				names = append(names, name.String())
			}

			if !slices.Equal(names, []string{tt.want}) {
				t.Errorf("releasing %s publishes %q, want %q", tt.tag, names, tt.want)
			}
			if copied := published + ":" + tt.tag; copied != tt.want {
				t.Errorf("shared tags of %s are copied from %q, want %q", tt.tag, copied, tt.want)
			}
		})
	}
}
