package scripts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"

	"go.yaml.in/yaml/v3"
)

type workflow struct {
	Permissions any            `yaml:"permissions"`
	Jobs        map[string]job `yaml:"jobs"`
}

type job struct {
	If          string `yaml:"if"`
	RunsOn      string `yaml:"runs-on"`
	Permissions any    `yaml:"permissions"`
	Steps       []step `yaml:"steps"`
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
		Dockers []struct {
			ImageTemplates []string `yaml:"image_templates"`
		} `yaml:"dockers"`
		Manifests []struct {
			NameTemplate string `yaml:"name_template"`
		} `yaml:"docker_manifests"`
	}
	readYAML(t, ".goreleaser.yml", &goreleaser)

	// The shared tags are copied from IMAGE:TAG, so each release must publish
	// that name and no other release's. "latest" and the major tag belong to
	// scripts/release-tags.sh, so no image is published under them here.
	published := sharedTagsStep(t).Env["IMAGE"]

	tests := []struct {
		name string
		tag  string
		// major, version and rawVersion are what GoReleaser derives from the tag.
		major      string
		version    string
		rawVersion string
		want       string
		// wantPlatforms are the images that the name above combines.
		wantPlatforms []string
	}{
		{
			"final release", "v1.2.0", "1", "1.2.0", "1.2.0", image + ":v1.2.0",
			[]string{image + ":v1.2.0-amd64", image + ":v1.2.0-arm64"},
		},
		{
			"pre-release leaves the final version's image alone", "v1.2.0-rc.1", "1", "1.2.0-rc.1", "1.2.0", image + ":v1.2.0-rc.1",
			[]string{image + ":v1.2.0-rc.1-amd64", image + ":v1.2.0-rc.1-arm64"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// GoReleaser cannot run here; its name templates are Go templates.
			fields := map[string]string{"Tag": tt.tag, "Major": tt.major, "Version": tt.version, "RawVersion": tt.rawVersion}
			render := func(text string) string {
				tmpl, err := template.New("name").Option("missingkey=error").Parse(text)
				if err != nil {
					t.Fatalf("failed to parse name template %q: %v", text, err)
				}
				var name strings.Builder
				if err := tmpl.Execute(&name, fields); err != nil {
					t.Fatalf("failed to render name template %q: %v", text, err)
				}
				return name.String()
			}

			var platforms []string
			for _, d := range goreleaser.Dockers {
				for _, text := range d.ImageTemplates {
					platforms = append(platforms, render(text))
				}
			}

			var names []string
			for _, m := range goreleaser.Manifests {
				names = append(names, render(m.NameTemplate))
			}

			if !slices.Equal(platforms, tt.wantPlatforms) {
				t.Errorf("releasing %s publishes platform images %q, want %q", tt.tag, platforms, tt.wantPlatforms)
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

// jobRuns evaluates a job's "if" condition against the github context. GitHub
// cannot run here; its comparisons and boolean operators parse as Go ones.
func jobRuns(t *testing.T, condition string, github map[string]string) bool {
	t.Helper()

	if condition == "" {
		return true
	}
	expr, err := parser.ParseExpr(strings.ReplaceAll(condition, "'", `"`))
	if err != nil {
		t.Fatalf("failed to parse condition %q: %v", condition, err)
	}

	var eval func(ast.Expr) any
	eval = func(expr ast.Expr) any {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			return eval(e.X)
		case *ast.BasicLit:
			if value, err := strconv.Unquote(e.Value); err == nil {
				return value
			}
		case *ast.SelectorExpr:
			if value, ok := github[types.ExprString(e)]; ok {
				return value
			}
		case *ast.BinaryExpr:
			switch e.Op {
			case token.LAND:
				return eval(e.X) == true && eval(e.Y) == true
			case token.LOR:
				return eval(e.X) == true || eval(e.Y) == true
			case token.EQL:
				return eval(e.X) == eval(e.Y)
			case token.NEQ:
				return eval(e.X) != eval(e.Y)
			}
		}
		t.Fatalf("condition %q holds something this test cannot evaluate: %s", condition, types.ExprString(expr))
		return nil
	}
	return eval(expr) == true
}

func TestOnlyTheOwnerReleases(t *testing.T) {
	var release workflow
	readYAML(t, ".github/workflows/releasing.yaml", &release)

	const owner, other = "patrickdappollonio", "someone-else"
	tests := []struct {
		name       string
		actor      string
		triggering string
		want       bool
	}{
		{"the owner pushes a tag", owner, owner, true},
		{"someone else pushes a tag", other, other, false},
		{"someone else re-runs the owner's release", owner, other, false},
		{"the owner re-runs someone else's release", other, owner, false},
	}

	for _, tt := range tests {
		for name, j := range release.Jobs {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				got := jobRuns(t, j.If, map[string]string{
					"github.actor":            tt.actor,
					"github.triggering_actor": tt.triggering,
				})

				if got != tt.want {
					t.Errorf("job %q with actor %q and triggering actor %q runs = %t, want %t", name, tt.actor, tt.triggering, got, tt.want)
				}
			})
		}
	}
}

func TestTestJobsCannotPublish(t *testing.T) {
	for _, path := range []string{".github/workflows/testing-commit.yaml", ".github/workflows/testing-pull-request.yaml"} {
		var tested workflow
		readYAML(t, path, &tested)

		for name, j := range tested.Jobs {
			// A job's own permissions replace the workflow's; with neither, the
			// repository default applies, which may allow writing.
			got := j.Permissions
			if got == nil {
				got = tested.Permissions
			}

			if want := map[string]any{"contents": "read"}; !reflect.DeepEqual(got, want) {
				t.Errorf("%s job %q has permissions %v, want %v", path, name, got, want)
			}
		}
	}
}

func TestBuildsUseAPatchedGo(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}

	// The workflows install the Go version that go.mod names.
	var named string
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, "go "); ok {
			named = "go" + strings.TrimSpace(value)
		}
	}

	if version.Compare(named, "go1.26.12") < 0 {
		t.Errorf("go.mod names %q, want go1.26.12 or later", named)
	}
}

func TestPullRequestsTestTheServerOnWindows(t *testing.T) {
	var pullRequest workflow
	readYAML(t, ".github/workflows/testing-pull-request.yaml", &pullRequest)

	// internal/server has tests that only build on Windows.
	const want = "go test ./internal/server"
	var ran []string
	for _, j := range pullRequest.Jobs {
		if j.RunsOn != "windows-latest" {
			continue
		}
		for _, s := range j.Steps {
			ran = append(ran, strings.TrimSpace(s.Run))
		}
	}

	if !slices.Contains(ran, want) {
		t.Errorf("Windows jobs run %q, want %q among them", ran, want)
	}
}
