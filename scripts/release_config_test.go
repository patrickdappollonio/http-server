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

	yaml "oneyaml.dev/go"
)

type workflow struct {
	Permissions any            `yaml:"permissions"`
	Jobs        map[string]job `yaml:"jobs"`
}

type job struct {
	If          string      `yaml:"if"`
	RunsOn      string      `yaml:"runs-on"`
	Permissions any         `yaml:"permissions"`
	Concurrency concurrency `yaml:"concurrency"`
	Steps       []step      `yaml:"steps"`
}

type concurrency struct {
	Group            string `yaml:"group"`
	Queue            string `yaml:"queue"`
	CancelInProgress any    `yaml:"cancel-in-progress"`
}

type step struct {
	Name            string            `yaml:"name"`
	Uses            string            `yaml:"uses"`
	If              string            `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	With            map[string]any    `yaml:"with"`
	Run             string            `yaml:"run"`
	Env             map[string]string `yaml:"env"`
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
			ImageTemplates     []string `yaml:"image_templates"`
			BuildFlagTemplates []string `yaml:"build_flag_templates"`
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
		{
			"tag without leading v", "1.2.0", "1", "1.2.0", "1.2.0", image + ":1.2.0",
			[]string{image + ":1.2.0-amd64", image + ":1.2.0-arm64"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// GoReleaser cannot run here; its name templates are Go templates.
			fields := map[string]string{"ProjectName": "http-server", "Tag": tt.tag, "Major": tt.major, "Version": tt.version, "RawVersion": tt.rawVersion}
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
			var descriptions []string
			for _, d := range goreleaser.Dockers {
				for _, text := range d.ImageTemplates {
					platforms = append(platforms, render(text))
				}
				for _, text := range d.BuildFlagTemplates {
					if strings.HasPrefix(text, "--label=org.opencontainers.image.description=") {
						descriptions = append(descriptions, render(text))
					}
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
			wantReleaseURL := "https://github.com/patrickdappollonio/http-server/releases/tag/" + tt.tag
			if len(descriptions) != len(goreleaser.Dockers) {
				t.Fatalf("found %d description labels across %d docker builds", len(descriptions), len(goreleaser.Dockers))
			}
			for _, desc := range descriptions {
				if !strings.HasSuffix(desc, " "+wantReleaseURL) {
					t.Errorf("releasing %s sets description %q, want release notes URL %q", tt.tag, desc, wantReleaseURL)
				}
			}
		})
	}
}

func TestReleaseLatestBadge(t *testing.T) {
	var release workflow
	readYAML(t, ".github/workflows/releasing.yaml", &release)

	goreleaserJob := release.Jobs["goreleaser"]
	if goreleaserJob.Concurrency.Group == "" {
		t.Errorf("goreleaser job concurrency.group = %q, want non-empty", goreleaserJob.Concurrency.Group)
	}
	if sharedGroup := release.Jobs["shared-tags"].Concurrency.Group; sharedGroup != "" && goreleaserJob.Concurrency.Group == sharedGroup {
		t.Errorf("goreleaser job concurrency.group = %q, must differ from shared-tags concurrency.group %q", goreleaserJob.Concurrency.Group, sharedGroup)
	}
	if goreleaserJob.Concurrency.Queue != "max" {
		t.Errorf("goreleaser job concurrency.queue = %q, want %q", goreleaserJob.Concurrency.Queue, "max")
	}
	if cancel := goreleaserJob.Concurrency.CancelInProgress; cancel != nil && cancel != false {
		t.Errorf("goreleaser job concurrency.cancel-in-progress = %v, want false or unset", cancel)
	}

	checkoutIdx := slices.IndexFunc(goreleaserJob.Steps, func(s step) bool {
		return strings.HasPrefix(s.Uses, "actions/checkout")
	})
	if checkoutIdx < 0 {
		t.Fatal(`releasing.yaml has no actions/checkout step in the goreleaser job`)
	}
	decideIdx := slices.IndexFunc(goreleaserJob.Steps, func(s step) bool {
		return strings.Contains(s.Run, "MAKE_LATEST")
	})
	if decideIdx < 0 {
		t.Fatal(`releasing.yaml has no step setting MAKE_LATEST in the goreleaser job`)
	}
	releaseIdx := slices.IndexFunc(goreleaserJob.Steps, func(s step) bool {
		return strings.HasPrefix(s.Uses, "goreleaser/goreleaser-action")
	})
	if releaseIdx < 0 {
		t.Fatal(`releasing.yaml has no goreleaser-action step in the goreleaser job`)
	}
	if checkoutIdx >= decideIdx {
		t.Errorf("actions/checkout step index = %d, must precede MAKE_LATEST step index %d", checkoutIdx, decideIdx)
	}
	if decideIdx >= releaseIdx {
		t.Errorf("MAKE_LATEST step index = %d, must precede goreleaser-action step index %d", decideIdx, releaseIdx)
	}
	if depth := goreleaserJob.Steps[checkoutIdx].With["fetch-depth"]; depth != 0 {
		t.Errorf("goreleaser checkout fetch-depth = %v (%T), want 0", depth, depth)
	}
	for _, idx := range []int{checkoutIdx, decideIdx, releaseIdx} {
		s := goreleaserJob.Steps[idx]
		if s.If != "" {
			t.Errorf("step %q has if = %q, want empty", s.Name, s.If)
		}
		if s.ContinueOnError != nil && s.ContinueOnError != false {
			t.Errorf("step %q has continue-on-error = %v, want false or unset", s.Name, s.ContinueOnError)
		}
	}

	releaseStep := goreleaserJob.Steps[releaseIdx]
	if val, overridden := releaseStep.Env["MAKE_LATEST"]; overridden {
		t.Errorf("goreleaser-action step env overrides MAKE_LATEST with %q", val)
	}

	decide := goreleaserJob.Steps[decideIdx]
	if got, want := decide.Env["TAG"], "${{ github.ref_name }}"; got != want {
		t.Errorf("MAKE_LATEST step TAG env = %q, want %q", got, want)
	}
	var scriptLines []string
	for line := range strings.Lines(decide.Run) {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			scriptLines = append(scriptLines, line)
		}
	}
	script := strings.Join(scriptLines, "")
	fetchPos := strings.Index(script, "git fetch --tags --force")
	tagsPos := strings.Index(script, "scripts/release-tags.sh")
	if fetchPos < 0 || tagsPos < 0 || fetchPos >= tagsPos {
		t.Errorf("MAKE_LATEST step must run %q before %q; got:\n%s", "git fetch --tags --force", "scripts/release-tags.sh", decide.Run)
	}

	scripts, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}

	stepTests := []struct {
		name       string
		tag        string
		existing   []string
		remoteOnly []string
		gitFails   bool
		wantFail   bool
		wantEnv    string
	}{
		{
			name:     "newest stable release sets MAKE_LATEST=true",
			tag:      "v3.7.4",
			existing: []string{"v2.11.7", "v3.7.3"},
			wantEnv:  "MAKE_LATEST=true",
		},
		{
			name:     "older backport sets MAKE_LATEST=false",
			tag:      "v2.11.7",
			existing: []string{"v3.7.4", "v2.11.6"},
			wantEnv:  "MAKE_LATEST=false",
		},
		{
			name:       "newer release pushed to origin after checkout sets MAKE_LATEST=false",
			tag:        "v2.11.7",
			existing:   []string{"v2.11.6"},
			remoteOnly: []string{"v3.7.4"},
			wantEnv:    "MAKE_LATEST=false",
		},
		{
			name:     "pre-release newer than stable sets MAKE_LATEST=false",
			tag:      "v4.0.0-rc.1",
			existing: []string{"v3.7.4"},
			wantEnv:  "MAKE_LATEST=false",
		},
		{
			name:     "newest stable beside a higher pre-release sets MAKE_LATEST=true",
			tag:      "v3.7.5",
			existing: []string{"v3.7.4", "v4.0.0-rc.1"},
			wantEnv:  "MAKE_LATEST=true",
		},
		{
			name:     "fails when the tags cannot be listed",
			tag:      "v1.0.0",
			gitFails: true,
			wantFail: true,
		},
	}

	for _, tt := range stepTests {
		t.Run(tt.name, func(t *testing.T) {
			remote := repoWith(t, slices.Concat(tt.existing, tt.remoteOnly, []string{tt.tag})...)
			dir := repoWith(t, append(slices.Clone(tt.existing), tt.tag)...)
			addRemote := exec.Command("git", "remote", "add", "origin", remote)
			addRemote.Dir = dir
			addRemote.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
			if out, err := addRemote.CombinedOutput(); err != nil {
				t.Fatalf("git remote add origin %q: %v\n%s", remote, err, out)
			}
			if err := os.Symlink(scripts, filepath.Join(dir, "scripts")); err != nil {
				t.Fatal(err)
			}

			envFile := filepath.Join(t.TempDir(), "github_env")
			cmd := exec.Command("bash", "-e", "-c", decide.Run)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GITHUB_ENV="+envFile, "TAG="+tt.tag)
			if tt.gitFails {
				cmd.Env = append(cmd.Env, "GIT_DIR="+filepath.Join(t.TempDir(), "missing"))
			}

			out, err := cmd.CombinedOutput()
			if failed := err != nil; failed != tt.wantFail {
				t.Fatalf("step failed = %t (%v), want %t; output:\n%s", failed, err, tt.wantFail, out)
			}
			if tt.wantFail {
				return
			}

			raw, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatalf("failed to read GITHUB_ENV: %v", err)
			}
			var makeLatestLines []string
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if strings.HasPrefix(line, "MAKE_LATEST=") {
					makeLatestLines = append(makeLatestLines, line)
				}
			}
			if !slices.Equal(makeLatestLines, []string{tt.wantEnv}) {
				t.Errorf("MAKE_LATEST lines in GITHUB_ENV = %q, want %q", makeLatestLines, []string{tt.wantEnv})
			}
		})
	}

	var goreleaser struct {
		Release struct {
			Prerelease string `yaml:"prerelease"`
			MakeLatest string `yaml:"make_latest"`
		} `yaml:"release"`
	}
	readYAML(t, ".goreleaser.yml", &goreleaser)

	if goreleaser.Release.Prerelease != "auto" {
		t.Errorf("goreleaser release.prerelease = %q, want %q", goreleaser.Release.Prerelease, "auto")
	}

	tmpl, err := template.New("make_latest").Option("missingkey=error").Parse(goreleaser.Release.MakeLatest)
	if err != nil {
		t.Fatalf("failed to parse release.make_latest %q: %v", goreleaser.Release.MakeLatest, err)
	}

	templateTests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "MAKE_LATEST=true marks release latest", env: map[string]string{"MAKE_LATEST": "true"}, want: "true"},
		{name: "MAKE_LATEST=false leaves latest badge alone", env: map[string]string{"MAKE_LATEST": "false"}, want: "false"},
		{name: "unset MAKE_LATEST leaves latest badge alone", env: map[string]string{}, want: "false"},
	}

	for _, tt := range templateTests {
		t.Run(tt.name, func(t *testing.T) {
			var rendered strings.Builder
			if err := tmpl.Execute(&rendered, map[string]any{"Env": tt.env}); err != nil {
				t.Fatalf("failed to render release.make_latest %q: %v", goreleaser.Release.MakeLatest, err)
			}
			if got := strings.TrimSpace(rendered.String()); got != tt.want {
				t.Errorf("release.make_latest rendered %q, want %q", got, tt.want)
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
