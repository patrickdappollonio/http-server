package server

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// exchange gives the files, folders or links at a and b each other's name in
// one step, so neither name is ever missing.
func exchange(a, b string) error {
	number, ok := map[string]uintptr{"amd64": 316, "arm64": 276, "arm": 382, "386": 353, "riscv64": 276}[runtime.GOARCH]
	if !ok {
		return syscall.ENOSYS
	}

	from, err := syscall.BytePtrFromString(a)
	if err != nil {
		return err
	}
	to, err := syscall.BytePtrFromString(b)
	if err != nil {
		return err
	}

	const (
		currentFolder  = ^uintptr(99) // AT_FDCWD
		renameExchange = 2
	)
	if _, _, errno := syscall.Syscall6(number, currentFolder, uintptr(unsafe.Pointer(from)), currentFolder, uintptr(unsafe.Pointer(to)), renameExchange, 0); errno != 0 {
		return errno
	}
	return nil
}

// keepExchanging exchanges a and b without a pause until the function it
// returns is called, or the test ends.
func keepExchanging(t *testing.T, a, b string) func() {
	t.Helper()

	if err := exchange(a, b); err != nil {
		t.Skipf("two files can't be exchanged in one step here: %v", err)
	}

	done := make(chan struct{})
	var swapper sync.WaitGroup
	swapper.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				if err := exchange(a, b); err != nil {
					t.Errorf("unable to exchange %q and %q: %v", a, b, err)
					return
				}
			}
		}
	})

	stop := sync.OnceFunc(func() {
		close(done)
		swapper.Wait()
	})
	t.Cleanup(stop)
	return stop
}

// visitFor has several visitors ask for target again and again for a while,
// and asks right about every answer. It fails the test for a request without an
// answer, for an answer that is an error of the server, and if right accepts
// none: a site that only fails shows nothing hidden either.
func visitFor(t *testing.T, duration time.Duration, addr, target string, right func(status int, body string) bool) {
	t.Helper()

	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 8},
	}
	defer client.CloseIdleConnections()

	deadline := time.Now().Add(duration)
	var answers, accepted atomic.Int64
	var visitors sync.WaitGroup
	for range 8 {
		visitors.Go(func() {
			for time.Now().Before(deadline) && !t.Failed() {
				resp, err := client.Get("http://" + addr + target)
				if err != nil {
					t.Errorf("GET %s got no answer: %v", target, err)
					return
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Errorf("unable to read the answer to GET %s: %v", target, err)
					return
				}

				answers.Add(1)
				if resp.StatusCode >= http.StatusInternalServerError {
					t.Errorf("GET %s = %d %q, want no error of the server", target, resp.StatusCode, body)
				}
				if right(resp.StatusCode, string(body)) {
					accepted.Add(1)
				}
			}
		})
	}
	visitors.Wait()

	if accepted.Load() == 0 {
		t.Errorf("GET %s got the right answer 0 times out of %d", target, answers.Load())
	}
}

// leaseFor takes a write lease on file and gives it up after a while. Until
// then, the system answers a program that opens the file that the file is busy.
func leaseFor(t *testing.T, file string, held time.Duration) {
	t.Helper()

	holder, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	giveUp := sync.OnceFunc(func() { holder.Close() })
	t.Cleanup(giveUp)
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, holder.Fd(), syscall.F_SETLEASE, syscall.F_WRLCK); errno != 0 {
		t.Skipf("no lease can be taken on a file here: %v", errno)
	}
	time.AfterFunc(held, giveUp)
}

// Someone who can write to the served folder keeps exchanging something in it
// with a link to a hidden file or folder, or to a folder outside. A request
// that arrives in between gets the public file or a 404.
func TestExchangingAFolderForALinkServesNothingHidden(t *testing.T) {
	const hidden = "hidden content"

	tests := []struct {
		name      string
		target    string
		exchanged string
		linkTo    string
		want      string
		leased    string
	}{
		{name: "a folder", target: "/d/page.txt", exchanged: "d", linkTo: ".http-server.d", want: "public"},
		{name: "a folder further up", target: "/up/in/deep/page.txt", exchanged: "up/in", linkTo: "../.http-server.d", want: "public"},
		{name: "a listed folder", target: "/d/?output=plain-list", exchanged: "d", linkTo: ".http-server.d", want: "page.txt\n"},
		{name: "a file", target: "/d/page.txt", exchanged: "d/page.txt", linkTo: ".http-server.txt", want: "public"},
		{name: "a folder for a link leading outside", target: "/d/page.txt", exchanged: "d", linkTo: "../outside", want: "public"},
		{name: "a listed folder for a link leading outside", target: "/d/?output=plain-list", exchanged: "d", linkTo: "../outside", want: "page.txt\n"},
		{name: "a file under a write lease", target: "/d/page.txt", exchanged: "d/page.txt", linkTo: ".http-server.txt", want: "public", leased: "d/page.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served := newSite(t, map[string]string{
				"d/page.txt":                   "public",
				"d/.http-server.txt":           hidden,
				"up/in/deep/page.txt":          "public",
				".http-server.d/page.txt":      hidden,
				".http-server.d/deep/page.txt": hidden,
				".http-server.d/" + hidden:     hidden,
			})
			writeFiles(t, filepath.Dir(served), map[string]string{"outside/page.txt": hidden, "outside/" + hidden: hidden})
			link(t, tt.linkTo, served, tt.exchanged+".link")
			addr := startSite(t, &Server{Path: served, ConfigFilePrefix: ".http-server"})
			if tt.leased != "" {
				leaseFor(t, filepath.Join(served, filepath.FromSlash(tt.leased)), 300*time.Millisecond)
			}
			keepExchanging(t, filepath.Join(served, tt.exchanged), filepath.Join(served, tt.exchanged+".link"))

			visitFor(t, 2*time.Second, addr, tt.target, func(status int, body string) bool {
				right := status == http.StatusOK && body == tt.want
				if !right && (status != http.StatusNotFound || strings.Contains(body, hidden)) {
					t.Errorf("GET %s = %d %q, want %q or a 404", tt.target, status, body, tt.want)
				}
				return right
			})
		})
	}
}

// Someone who can write to the served folder keeps exchanging something in it
// with a link to what the server has no permission to read. A request that
// arrives in between gets the public file or a 404, never an error.
func TestExchangingForALinkToSomethingUnreadableIsNoErrorOfTheServer(t *testing.T) {
	tests := []struct {
		name      string
		target    string
		exchanged string
		linkTo    string
		want      string
	}{
		{name: "a folder for a link to one outside", target: "/d/page.txt", exchanged: "d", linkTo: "../locked", want: "public"},
		{name: "a folder for a link to one inside", target: "/d/page.txt", exchanged: "d", linkTo: "locked", want: "public"},
		{name: "a listed folder for a link to one inside", target: "/d/?output=plain-list", exchanged: "d", linkTo: "locked", want: "locked.txt\npage.txt\n"},
		{name: "a file for a link to one inside", target: "/d/page.txt", exchanged: "d/page.txt", linkTo: "../locked.txt", want: "public"},
		{name: "a file for a link to one beside it", target: "/d/page.txt", exchanged: "d/page.txt", linkTo: "locked.txt", want: "public"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served := newSite(t, map[string]string{"d/page.txt": "public", "d/locked.txt": "locked", "locked/page.txt": "locked", "locked.txt": "locked"})
			writeFiles(t, filepath.Dir(served), map[string]string{"locked/page.txt": "locked"})
			link(t, tt.linkTo, served, tt.exchanged+".link")
			for _, locked := range []string{"../locked", "locked", "locked.txt", "d/locked.txt"} {
				lockFolder(t, filepath.Join(served, locked))
			}
			addr := startSite(t, &Server{Path: served})
			keepExchanging(t, filepath.Join(served, tt.exchanged), filepath.Join(served, tt.exchanged+".link"))

			visitFor(t, 2*time.Second, addr, tt.target, func(status int, body string) bool {
				right := status == http.StatusOK && body == tt.want
				if !right && status != http.StatusNotFound {
					t.Errorf("GET %s = %d %q, want %q or a 404", tt.target, status, body, tt.want)
				}
				return right
			})
		})
	}
}

// openPipes returns the named pipes below folder that this process has open.
func openPipes(t *testing.T, folder string) []string {
	t.Helper()

	const descriptors = "/proc/self/fd"
	entries, err := os.ReadDir(descriptors)
	if err != nil {
		t.Skipf("the open files of a process can't be listed: %v", err)
	}

	var pipes []string
	for _, entry := range entries {
		location := filepath.Join(descriptors, entry.Name())
		info, err := os.Stat(location)
		if err != nil || info.Mode().Type() != os.ModeNamedPipe {
			continue
		}
		if name, err := os.Readlink(location); err == nil && strings.HasPrefix(name, folder) {
			pipes = append(pipes, name)
		}
	}
	return pipes
}

func TestExchangingAFileForAPipeKeepsNoRequestWaiting(t *testing.T) {
	tests := []struct {
		name      string
		target    string
		exchanged string
		want      string
		leased    bool
	}{
		{name: "a file", target: "/d/page.txt", exchanged: "site/d/page.txt", want: "public"},
		{name: "a file under a write lease", target: "/d/page.txt", exchanged: "site/d/page.txt", want: "public", leased: true},
		{name: "the folder of a file", target: "/d/page.txt", exchanged: "site/d", want: "public"},
		{name: "a listed folder", target: "/d/?output=plain-list", exchanged: "site/d", want: "page.txt\n"},
		{name: "the served folder", target: "/d/page.txt", exchanged: "site", want: "public"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			writeFiles(t, parent, map[string]string{"site/d/page.txt": "public"})
			addr := startSite(t, &Server{Path: filepath.Join(parent, "site")})

			pipe(t, parent, "pipe")
			names := []string{filepath.Join(parent, tt.exchanged), filepath.Join(parent, "pipe")}
			if tt.leased {
				leaseFor(t, names[0], 300*time.Millisecond)
			}
			stop := keepExchanging(t, names[0], names[1])

			// The site can't stop while a request waits for a writer.
			t.Cleanup(func() {
				stop()
				for _, name := range names {
					if info, err := os.Lstat(name); err != nil || info.Mode().Type() != os.ModeNamedPipe {
						continue
					}
					if w, err := os.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
						w.Close()
					}
				}
			})

			visitFor(t, 2*time.Second, addr, tt.target, func(_ int, body string) bool { return body == tt.want })
			if pipes := openPipes(t, parent); len(pipes) > 0 {
				t.Errorf("GET %s left the pipes %q open", tt.target, pipes)
			}
		})
	}
}

// A file server for Windows clients takes such a lease on a file a client has
// open. The system asks it to give the lease up when another program opens the
// file, and answers that program that the file is busy unless it wants to wait.
func TestFileUnderAWriteLeaseIsSentOnceTheLeaseIsGivenUp(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	addr := startSite(t, &Server{Path: served})

	holder, err := os.OpenFile(filepath.Join(served, "page.txt"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	giveUp := sync.OnceFunc(func() { holder.Close() })
	t.Cleanup(giveUp)
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, holder.Fd(), syscall.F_SETLEASE, syscall.F_WRLCK); errno != 0 {
		t.Skipf("no lease can be taken on a file here: %v", errno)
	}

	// Long enough for the request to find the file busy first.
	time.AfterFunc(200*time.Millisecond, giveUp)

	if got := get(t, addr, "/page.txt"); got.status != http.StatusOK || got.body != "page" {
		t.Errorf("GET /page.txt = %d %q, want 200 %q", got.status, got.body, "page")
	}
}

// The file is exchanged for a pipe right after the system answered that it is
// busy, at the one moment where opening it again would wait.
func TestFileUnderAWriteLeaseExchangedForAPipeKeepsNoRequestWaiting(t *testing.T) {
	folder := t.TempDir()
	writeFiles(t, folder, map[string]string{"page.txt": "public"})
	page := filepath.Join(folder, "page.txt")
	pipe(t, folder, "pipe")
	leaseFor(t, page, time.Second)

	looks := 0
	done := make(chan error, 1)
	go func() {
		f, err := openUnleased(func(flag int) (*os.File, error) {
			if looks++; looks == 2 {
				if err := exchange(page, filepath.Join(folder, "pipe")); err != nil {
					return nil, err
				}
			}
			return os.OpenFile(page, flag, 0)
		})
		if err == nil {
			f.Close()
		}
		done <- err
	}()

	select {
	case err := <-done:
		if errors.Is(err, syscall.ENOSYS) {
			t.Skipf("two files can't be exchanged in one step here: %v", err)
		}
		if !errors.Is(err, errReplaced) {
			t.Errorf("openUnleased() = %v after %d looks, want that the file was replaced", err, looks)
		}
	case <-time.After(3 * time.Second):
		t.Error("openUnleased() is stuck opening a named pipe")
	}
}

// unshared starts a shell with mounts of its own that runs script, which gets
// folder as $1, and then waits. It returns the number of the process and a
// function that stops it at once.
func unshared(t *testing.T, script, folder string) (int, func()) {
	t.Helper()

	// The shell needs no program to wait: read is its own.
	cmd := exec.CommandContext(t.Context(), "unshare", "--user", "--map-root-user", "--mount", "sh", "-c",
		script+` && echo ready && read -r wait`, "sh", folder)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var failure strings.Builder
	cmd.Stderr = &failure
	if err := cmd.Start(); err != nil {
		t.Skipf("no process with mounts of its own can be started here: %v", err)
	}
	stop := sync.OnceFunc(func() {
		cmd.Process.Kill()
		stdin.Close()
		cmd.Wait()
	})
	t.Cleanup(stop)

	if line, _ := bufio.NewReader(stdout).ReadString('\n'); line != "ready\n" {
		stop()
		t.Skipf("no process can change its mounts here: %s", failure.String())
	}
	return cmd.Process.Pid, stop
}

// otherRoot starts a process that has root as its root folder, as a process in
// a container does. It returns the number of the process and a function that
// stops it at once.
func otherRoot(t *testing.T, root string) (int, func()) {
	t.Helper()

	return unshared(t, `mount --bind "$1" "$1" && cd "$1" && mkdir -p old && pivot_root . old`, root)
}

// otherMounts starts a process that has the root folder of this one, and an
// empty folder of its own mounted over folder, where it writes page.txt. It
// returns the number of the process.
func otherMounts(t *testing.T, folder string) int {
	t.Helper()

	pid, _ := unshared(t, `mount -t tmpfs none "$1" && echo "that process" > "$1/page.txt"`, folder)
	return pid
}

// Both roots have a folder with the same path, and the link to the root of the
// other process reads "/" like the path of this one.
func TestFolderOfAnotherContainerIsTheOneServed(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "this container", "own.txt": "this container"})
	container := t.TempDir()
	theirs := filepath.Join(container, served)
	writeFiles(t, theirs, map[string]string{"page.txt": "that container", "sub/inner.txt": "inner"})
	link(t, "sub/inner.txt", theirs, "relative.txt")
	link(t, "../page.txt", theirs, "sub/up.txt")
	link(t, filepath.Join(served, "page.txt"), theirs, "absolute.txt")

	pid, _ := otherRoot(t, container)
	root := fmt.Sprintf("/proc/%d/root", pid)
	if text, err := os.Readlink(root); err != nil || text != "/" {
		t.Skipf("%s reads %q, %v, want \"/\"", root, text, err)
	}

	t.Run("the served folder", func(t *testing.T) {
		addr := startSite(t, &Server{Path: root + served})

		wantBody(t, addr, "/page.txt", "that container")
		wantBody(t, addr, "/sub/inner.txt", "inner")
		wantBody(t, addr, "/relative.txt", "inner")
		wantBody(t, addr, "/sub/up.txt", "that container")
		wantBody(t, addr, "/?output=plain-list", "sub/\npage.txt\nrelative.txt\n")
		wantNotFound(t, addr, "/own.txt")
		wantNotFound(t, addr, "/absolute.txt")
	})

	t.Run("a custom 404 page outside the served folder, one of that container, is sent", func(t *testing.T) {
		writeFiles(t, filepath.Dir(served), map[string]string{"404.html": "our page"})
		addr := startSite(t, &Server{Path: root + served, CustomNotFoundPage: filepath.Join(filepath.Dir(served), "404.html")})

		if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "our page" {
			t.Errorf("GET /missing = %d %q, want 404 with the page of this container", got.status, got.body)
		}
	})

	t.Run("a custom 404 page of that container in the served folder", func(t *testing.T) {
		writeFiles(t, theirs, map[string]string{"errors/404.html": "their page"})
		addr := startSite(t, &Server{Path: root + served, CustomNotFoundPage: root + filepath.Join(served, "errors", "404.html")})

		if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "their page" {
			t.Errorf("GET /missing = %d %q, want 404 with the page of that container", got.status, got.body)
		}
	})
}

// Inside another process's root, a link with a full path or steps back (..)
// past that root must be refused, both at startup and after the server is
// running, rather than leading to the server's own files or following inside.
func TestFullPathLinksAndStepsPastAnotherProcessRootAreRefused(t *testing.T) {
	const secret = "private key of the server"

	// Enough ".." segments to climb past /proc/self/fd/<n>/root to "/".
	climbToHost := func(abs string) string {
		return strings.Repeat("../", 12) + strings.TrimPrefix(abs, "/")
	}

	t.Run("at startup", func(t *testing.T) {
		tests := []struct {
			name  string
			setup func(t *testing.T, container, hostPrivate string) string
		}{
			{
				name: "full-path link to a server folder",
				setup: func(t *testing.T, container, hostPrivate string) string {
					link(t, hostPrivate, container, "site")
					return "/site"
				},
			},
			{
				name: "full-path link to a folder that also exists in the container",
				setup: func(t *testing.T, container, hostPrivate string) string {
					writeFiles(t, filepath.Join(container, hostPrivate), map[string]string{"key.txt": "container copy"})
					link(t, hostPrivate, container, "site")
					return "/site"
				},
			},
			{
				name: "relative link stepping back past the container root",
				setup: func(t *testing.T, container, hostPrivate string) string {
					// Exists in the container too so os.Stat in struct validation passes.
					writeFiles(t, filepath.Join(container, hostPrivate), map[string]string{"key.txt": "container copy"})
					link(t, climbToHost(hostPrivate), container, "site")
					return "/site"
				},
			},
			{
				name: "steps back past the container root in --path",
				setup: func(t *testing.T, container, hostPrivate string) string {
					writeFiles(t, filepath.Join(container, "sub"), map[string]string{"a.txt": "a"})
					writeFiles(t, filepath.Join(container, hostPrivate), map[string]string{"key.txt": "container copy"})
					return "/sub/" + climbToHost(hostPrivate)
				},
			},
			{
				name: "full-path link to a folder that exists only in the container",
				setup: func(t *testing.T, container, _ string) string {
					writeFiles(t, filepath.Join(container, "container_only_dir"), map[string]string{"key.txt": "container only"})
					link(t, "/container_only_dir", container, "site")
					return "/site"
				},
			},
			{
				name: "relative link stepping back past the container root to a missing host path",
				setup: func(t *testing.T, container, hostPrivate string) string {
					link(t, climbToHost(filepath.Join(hostPrivate, "missing")), container, "site")
					return "/site"
				},
			},
			{
				name: "steps back past the container root in --path to a missing host path",
				setup: func(t *testing.T, container, hostPrivate string) string {
					writeFiles(t, filepath.Join(container, "sub"), map[string]string{"a.txt": "a"})
					return "/sub/" + climbToHost(filepath.Join(hostPrivate, "missing"))
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				hostPrivate := filepath.Join(t.TempDir(), "private")
				writeFiles(t, hostPrivate, map[string]string{"key.txt": secret})
				container := t.TempDir()
				rel := tt.setup(t, container, hostPrivate)
				pid, _ := otherRoot(t, container)

				s := &Server{
					Path:        fmt.Sprintf("/proc/%d/root%s", pid, rel),
					Port:        5000,
					ETagMaxSize: "5M",
					LogOutput:   io.Discard,
				}
				err := s.Validate()
				if err == nil || !strings.Contains(err.Error(), "another process") {
					t.Errorf("Validate() = %v, want an error saying why the path inside another process's root was refused", err)
				}
			})
		}

		custom404Tests := []struct {
			name  string
			setup func(t *testing.T, container, hostPrivate string) string
		}{
			{
				name: "custom 404 via full-path link to a server file",
				setup: func(t *testing.T, container, hostPrivate string) string {
					link(t, filepath.Join(hostPrivate, "key.txt"), container, "404.html")
					return "/404.html"
				},
			},
			{
				name: "custom 404 via relative link stepping back past the container root",
				setup: func(t *testing.T, container, hostPrivate string) string {
					link(t, climbToHost(filepath.Join(hostPrivate, "key.txt")), container, "404.html")
					return "/404.html"
				},
			},
			{
				name: "custom 404 stepping back past the container root directly",
				setup: func(t *testing.T, container, hostPrivate string) string {
					writeFiles(t, filepath.Join(container, "sub"), map[string]string{"a.txt": "a"})
					return "/sub/" + climbToHost(filepath.Join(hostPrivate, "key.txt"))
				},
			},
		}

		for _, tt := range custom404Tests {
			t.Run(tt.name, func(t *testing.T) {
				hostPrivate := filepath.Join(t.TempDir(), "private")
				writeFiles(t, hostPrivate, map[string]string{"key.txt": secret})
				container := t.TempDir()
				writeFiles(t, filepath.Join(container, "site"), map[string]string{"page.txt": "page"})
				rel := tt.setup(t, container, hostPrivate)
				pid, _ := otherRoot(t, container)

				s := &Server{
					Path:               fmt.Sprintf("/proc/%d/root/site", pid),
					CustomNotFoundPage: fmt.Sprintf("/proc/%d/root%s", pid, rel),
					Port:               5000,
					ETagMaxSize:        "5M",
					LogOutput:          io.Discard,
				}
				err := s.Validate()
				if err == nil || !strings.Contains(err.Error(), `"custom-404"`) || !strings.Contains(err.Error(), "another process") {
					t.Errorf("Validate() = %v, want a custom-404 error refusing the escape past another process's root", err)
				}
			})
		}
	})

	t.Run("while running", func(t *testing.T) {
		tests := []struct {
			name    string
			replace func(t *testing.T, container, hostPrivate string)
		}{
			{
				name: "replaced by a full-path link to a server folder",
				replace: func(t *testing.T, container, hostPrivate string) {
					link(t, hostPrivate, container, "site")
				},
			},
			{
				name: "replaced by a relative link stepping back past the container root",
				replace: func(t *testing.T, container, hostPrivate string) {
					link(t, climbToHost(hostPrivate), container, "site")
				},
			},
			{
				name: "replaced by a full-path link to another folder in the container",
				replace: func(t *testing.T, container, _ string) {
					writeFiles(t, filepath.Join(container, "other"), map[string]string{"key.txt": "other container file"})
					link(t, "/other", container, "site")
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				hostDir := t.TempDir()
				hostPrivate := filepath.Join(hostDir, "private")
				writeFiles(t, hostPrivate, map[string]string{"key.txt": secret})
				writeFiles(t, hostDir, map[string]string{"404.html": "our 404"})

				container := t.TempDir()
				writeFiles(t, filepath.Join(container, "site"), map[string]string{"key.txt": "container file"})
				pid, _ := otherRoot(t, container)

				addr := startSite(t, &Server{
					Path:               fmt.Sprintf("/proc/%d/root/site", pid),
					CustomNotFoundPage: filepath.Join(hostDir, "404.html"),
				})
				wantBody(t, addr, "/key.txt", "container file")
				if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "our 404" {
					t.Fatalf("GET /missing before replace = %d %q, want 404 %q", got.status, got.body, "our 404")
				}

				if err := os.Rename(filepath.Join(container, "site"), filepath.Join(container, "site.away")); err != nil {
					t.Fatal(err)
				}
				tt.replace(t, container, hostPrivate)

				if got := get(t, addr, "/key.txt"); got.status != http.StatusNotFound || got.body != "our 404" {
					t.Errorf("GET /key.txt = %d %q, want 404 %q", got.status, got.body, "our 404")
				}
				if got := get(t, addr, "/?output=plain-list"); got.status != http.StatusNotFound || strings.Contains(got.body, "key.txt") {
					t.Errorf("GET /?output=plain-list = %d %q, want 404 without listing", got.status, got.body)
				}
			})
		}
	})
}

// The link to the root of the other process reads "/" and leads to the root
// folder of this one, where the other process has another folder mounted.
func TestFolderOfAProcessWithItsOwnMountsIsTheOneServed(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "this process", "own.txt": "this process"})
	addr := startSite(t, &Server{Path: fmt.Sprintf("/proc/%d/root%s", otherMounts(t, served), served)})

	wantBody(t, addr, "/page.txt", "that process\n")
	wantBody(t, addr, "/?output=plain-list", "page.txt\n")
	wantNotFound(t, addr, "/own.txt")
}

// Inside another process's root, _redirections as a link with a full path or
// with steps back (..) past that root must never read the server's own files or
// log any line from them, and must stop startup or reject a reload.
func TestRedirectionsLinkInsideAnotherProcessRootIsRefused(t *testing.T) {
	const secretLine = "root:x:0:0:secretline"

	climbToHost := func(abs string) string {
		return strings.Repeat("../", 12) + strings.TrimPrefix(abs, "/")
	}

	hostDir := t.TempDir()
	hostRules := filepath.Join(hostDir, "rules")
	hostSecret := filepath.Join(hostDir, "secret")
	writeFiles(t, hostDir, map[string]string{
		"rules":  "/old /ours temporary\n",
		"secret": secretLine + "\n",
	})

	t.Run("at startup", func(t *testing.T) {
		tests := []struct {
			name   string
			target string
		}{
			{name: "full-path link to valid server rules", target: hostRules},
			{name: "full-path link to a server file with invalid syntax", target: hostSecret},
			{name: "relative link stepping back past the container root", target: climbToHost(hostSecret)},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				container := t.TempDir()
				writeFiles(t, filepath.Join(container, "site"), map[string]string{"page.txt": "page"})
				link(t, tt.target, filepath.Join(container, "site"), "_redirections")
				pid, _ := otherRoot(t, container)

				s := &Server{Path: fmt.Sprintf("/proc/%d/root/site", pid), Port: 5000, ETagMaxSize: "5M", LogOutput: io.Discard}
				if err := s.Validate(); err != nil {
					t.Fatalf("Validate() returned unexpected error: %v", err)
				}
				err := s.LoadRedirectionsIfEnabled()
				if err == nil {
					t.Fatalf("LoadRedirectionsIfEnabled() = nil, want an error refusing the link")
				}
				if strings.Contains(err.Error(), secretLine) {
					t.Errorf("LoadRedirectionsIfEnabled() error exposed %q: %v", secretLine, err)
				}
			})
		}
	})

	t.Run("on reload", func(t *testing.T) {
		container := t.TempDir()
		siteDir := filepath.Join(container, "site")
		writeFiles(t, siteDir, map[string]string{
			"page.txt":      "page",
			"_redirections": "/old /theirs temporary\n",
			"rules.txt":     "/old /updated temporary\n",
		})
		pid, _ := otherRoot(t, container)
		servedPath := fmt.Sprintf("/proc/%d/root/site", pid)

		var logged serverLog
		load := func(s *Server) error {
			s.Path, s.Port, s.ETagMaxSize, s.LogOutput = servedPath, 5000, "5M", &logged
			if err := s.Validate(); err != nil {
				return err
			}
			return s.LoadRedirectionsIfEnabled()
		}

		first, site := &Server{}, &reloadable{}
		if err := load(first); err != nil {
			t.Fatal(err)
		}
		if err := site.use(first); err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(site)
		t.Cleanup(ts.Close)
		addr := ts.Listener.Addr().String()

		if got := get(t, addr, "/old"); got.header.Get("Location") != "/theirs" {
			t.Fatalf("GET /old after startup = %d to %q, want /theirs", got.status, got.header.Get("Location"))
		}

		rejected := []struct {
			name   string
			target string
		}{
			{name: "full-path link to valid server rules", target: hostRules},
			{name: "full-path link to a server file with invalid syntax", target: hostSecret},
			{name: "relative link stepping back past the container root", target: climbToHost(hostSecret)},
		}

		for _, tt := range rejected {
			t.Run(tt.name, func(t *testing.T) {
				relink(t, tt.target, siteDir, "_redirections")
				earlier := len(logged.String())
				site.reload(load, nil)
				text := logged.String()[earlier:]

				if !strings.Contains(text, "Reload not applied") {
					t.Errorf("reload logged %q, want it to be rejected", text)
				}
				if strings.Contains(text, secretLine) {
					t.Errorf("reload logged %q from the server's own file", secretLine)
				}
				if got := get(t, addr, "/old"); got.header.Get("Location") != "/theirs" {
					t.Errorf("GET /old after rejected reload = %d to %q, want /theirs", got.status, got.header.Get("Location"))
				}
			})
		}

		t.Run("relative link inside the container root is applied", func(t *testing.T) {
			relink(t, "rules.txt", siteDir, "_redirections")
			earlier := len(logged.String())
			site.reload(load, nil)
			text := logged.String()[earlier:]

			if !strings.Contains(text, "Reload applied") {
				t.Errorf("reload logged %q, want Reload applied", text)
			}
			if got := get(t, addr, "/old"); got.header.Get("Location") != "/updated" {
				t.Errorf("GET /old after reload = %d to %q, want /updated", got.status, got.header.Get("Location"))
			}
		})
	})
}

// Loading, stating, and opening _redirections at startup and on reload must
// work when the served folder and _redirections are readable under another
// process's root even if that root or any ancestor (including the immediate
// parent of a linked rules file) is execute-only.
func TestRedirectionsLoadUnderExecuteOnlyAncestorInAnotherProcessRoot(t *testing.T) {
	tests := []struct {
		name       string
		relSite    string
		linkTarget string
		relRules   string
		lockPath   func(container string) string
	}{
		{
			name:     "execute-only ancestor above served folder",
			relSite:  "/restricted/site",
			relRules: "/restricted/site/_redirections",
			lockPath: func(container string) string {
				return filepath.Join(container, "restricted")
			},
		},
		{
			name:     "execute-only container root",
			relSite:  "/site",
			relRules: "/site/_redirections",
			lockPath: func(container string) string {
				return container
			},
		},
		{
			name:       "redirections link into execute-only parent folder",
			relSite:    "/restricted/site",
			linkTarget: "../rules",
			relRules:   "/restricted/rules",
			lockPath: func(container string) string {
				return filepath.Join(container, "restricted")
			},
		},
		{
			name:       "redirections link into execute-only container root",
			relSite:    "/site",
			linkTarget: "../rules",
			relRules:   "/rules",
			lockPath: func(container string) string {
				return container
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := t.TempDir()
			siteDir := filepath.Join(container, filepath.FromSlash(tt.relSite))
			rulesFile := filepath.Join(container, filepath.FromSlash(tt.relRules))
			writeFiles(t, siteDir, map[string]string{"page.txt": "page"})
			writeFiles(t, filepath.Dir(rulesFile), map[string]string{filepath.Base(rulesFile): "/old /first temporary\n"})
			if tt.linkTarget != "" {
				link(t, tt.linkTarget, siteDir, "_redirections")
			}
			rulesInfo, err := os.Stat(rulesFile)
			if err != nil {
				t.Fatal(err)
			}

			pid, _ := otherRoot(t, container)
			locked := tt.lockPath(container)
			if err := os.Chmod(locked, 0o111); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(locked, 0o755) })
			if f, err := os.Open(locked); err == nil {
				f.Close()
				t.Skip("this user can read a folder without read permission")
			}

			servedPath := fmt.Sprintf("/proc/%d/root%s", pid, tt.relSite)
			var logged serverLog
			load := func(s *Server) error {
				s.Path, s.Port, s.ETagMaxSize, s.LogOutput = servedPath, 5000, "5M", &logged
				if err := s.Validate(); err != nil {
					return err
				}
				return s.LoadRedirectionsIfEnabled()
			}

			first, site := &Server{}, &reloadable{}
			if err := load(first); err != nil {
				t.Fatalf("startup load(%q) = %v, want nil", servedPath, err)
			}
			if err := site.use(first); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(site)
			t.Cleanup(ts.Close)
			addr := ts.Listener.Addr().String()

			if got := get(t, addr, "/old"); got.header.Get("Location") != "/first" {
				t.Errorf("GET /old after startup = %d to %q, want /first", got.status, got.header.Get("Location"))
			}

			target := privatePath{location: servedPath, rulesDir: true}
			statInfo, err := statPrivatePath(target)
			if err != nil {
				t.Errorf("statPrivatePath(%q) = %v, want nil", servedPath, err)
			} else if !os.SameFile(statInfo, rulesInfo) {
				t.Errorf("statPrivatePath(%q) returned unexpected file identity", servedPath)
			}

			opened, err := openPrivatePath(target, nil)
			if err != nil {
				t.Errorf("openPrivatePath(%q) = %v, want nil", servedPath, err)
			} else if opened == nil {
				t.Errorf("openPrivatePath(%q) = nil, want loaded rules file", servedPath)
			} else {
				t.Cleanup(func() {
					if opened.file != nil {
						opened.file.Close()
					}
				})
				if !os.SameFile(opened.info, rulesInfo) {
					t.Errorf("openPrivatePath(%q) returned unexpected file identity", servedPath)
				}
			}

			if err := os.WriteFile(rulesFile, []byte("/old /second temporary\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			earlier := len(logged.String())
			site.reload(load, nil)
			if text := logged.String()[earlier:]; !strings.Contains(text, "Reload applied") {
				t.Errorf("reload logged %q, want Reload applied", text)
			}
			if got := get(t, addr, "/old"); got.header.Get("Location") != "/second" {
				t.Errorf("GET /old after reload = %d to %q, want /second", got.status, got.header.Get("Location"))
			}
		})
	}
}

// Loading a custom 404 page outside the served folder under another process's
// root must work at startup and reload even when that root or an ancestor
// folder above the page is execute-only.
func TestCustomNotFoundPageUnderExecuteOnlyAncestorInAnotherProcessRoot(t *testing.T) {
	tests := []struct {
		name     string
		relSite  string
		relPage  string
		lockPath func(container string) string
	}{
		{
			name:    "execute-only ancestor above custom 404 page",
			relSite: "/restricted/site",
			relPage: "/restricted/pages/404.html",
			lockPath: func(container string) string {
				return filepath.Join(container, "restricted")
			},
		},
		{
			name:    "execute-only container root",
			relSite: "/site",
			relPage: "/pages/404.html",
			lockPath: func(container string) string {
				return container
			},
		},
		{
			name:    "execute-only immediate parent of custom 404 page",
			relSite: "/site",
			relPage: "/restricted/404.html",
			lockPath: func(container string) string {
				return filepath.Join(container, "restricted")
			},
		},
		{
			name:    "custom 404 page directly in execute-only container root",
			relSite: "/site",
			relPage: "/404.html",
			lockPath: func(container string) string {
				return container
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := t.TempDir()
			siteDir := filepath.Join(container, filepath.FromSlash(tt.relSite))
			pageFile := filepath.Join(container, filepath.FromSlash(tt.relPage))
			writeFiles(t, siteDir, map[string]string{"page.txt": "page"})
			writeFiles(t, filepath.Dir(pageFile), map[string]string{filepath.Base(pageFile): "first page"})

			pid, _ := otherRoot(t, container)
			locked := tt.lockPath(container)
			if err := os.Chmod(locked, 0o111); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(locked, 0o755) })
			if f, err := os.Open(locked); err == nil {
				f.Close()
				t.Skip("this user can read a folder without read permission")
			}

			servedPath := fmt.Sprintf("/proc/%d/root%s", pid, tt.relSite)
			customPage := fmt.Sprintf("/proc/%d/root%s", pid, tt.relPage)
			var logged serverLog
			load := func(s *Server) error {
				s.Path, s.CustomNotFoundPage = servedPath, customPage
				s.Port, s.ETagMaxSize, s.LogOutput = 5000, "5M", &logged
				return s.Validate()
			}

			first, site := &Server{}, &reloadable{}
			if err := load(first); err != nil {
				t.Fatalf("startup load(%q) = %v, want nil", customPage, err)
			}
			if err := site.use(first); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(site)
			t.Cleanup(ts.Close)
			addr := ts.Listener.Addr().String()

			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "first page" {
				t.Errorf("GET /missing after startup = %d %q, want 404 %q", got.status, got.body, "first page")
			}

			if err := os.WriteFile(pageFile, []byte("second page"), 0o644); err != nil {
				t.Fatal(err)
			}
			earlier := len(logged.String())
			site.reload(load, nil)
			if text := logged.String()[earlier:]; !strings.Contains(text, "Reload applied") {
				t.Errorf("reload logged %q, want Reload applied", text)
			}
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "second page" {
				t.Errorf("GET /missing after reload = %d %q, want 404 %q", got.status, got.body, "second page")
			}
		})
	}
}

// Swapping an ancestor directory inside another process's root with a full-path
// symlink to a host directory must never cause custom-404 or _redirections
// loading, stating, or opening to read or match host files.
func TestSwappingAncestorInAnotherProcessRootNeverOpensHostFiles(t *testing.T) {
	t.Run("custom 404 page outside served folder", func(t *testing.T) {
		const containerBody, hostSecret = "container 404", "host secret 404"

		hostDir := t.TempDir()
		writeFiles(t, hostDir, map[string]string{"404.html": hostSecret})

		container := t.TempDir()
		writeFiles(t, container, map[string]string{
			"site/page.txt":      "page",
			"pages/sub/404.html": containerBody,
		})
		link(t, hostDir, filepath.Join(container, "pages"), "sub.link")

		pid, _ := otherRoot(t, container)
		servedPath := fmt.Sprintf("/proc/%d/root/site", pid)
		customPage := fmt.Sprintf("/proc/%d/root/pages/sub/404.html", pid)

		keepExchanging(t, filepath.Join(container, "pages", "sub"), filepath.Join(container, "pages", "sub.link"))

		var successes atomic.Int64
		var wg sync.WaitGroup
		deadline := time.Now().Add(3 * time.Second)
		for range 4 {
			wg.Go(func() {
				s := &Server{
					Path:               servedPath,
					CustomNotFoundPage: customPage,
					ETagMaxSize:        "5M",
					LogOutput:          io.Discard,
				}
				for i := 0; !t.Failed() && (i < 150 || (successes.Load() == 0 && time.Now().Before(deadline))); i++ {
					page, err := s.loadNotFoundPage()
					if err != nil {
						if strings.Contains(err.Error(), hostSecret) {
							t.Errorf("loadNotFoundPage() error leaked host content: %v", err)
							return
						}
						continue
					}
					if string(page.body) != containerBody {
						t.Errorf("loadNotFoundPage() body = %q, want %q", string(page.body), containerBody)
						return
					}
					successes.Add(1)
				}
			})
		}
		wg.Wait()

		if !t.Failed() && successes.Load() == 0 {
			t.Error("loadNotFoundPage() succeeded 0 times during concurrent ancestor swaps")
		}
	})

	redirectionsTests := []struct {
		name  string
		setup func(t *testing.T, container, hostDir string) (relSite, swapDir, swapLink, containerRules, hostRules string)
	}{
		{
			name: "redirections inside served folder",
			setup: func(t *testing.T, container, hostDir string) (string, string, string, string, string) {
				t.Helper()
				writeFiles(t, hostDir, map[string]string{
					"site/page.txt":      "page",
					"site/_redirections": "/old /host-secret temporary\n",
				})
				writeFiles(t, container, map[string]string{
					"a/sub/site/page.txt":      "page",
					"a/sub/site/_redirections": "/old /container temporary\n",
				})
				link(t, hostDir, filepath.Join(container, "a"), "sub.link")
				return "/a/sub/site",
					filepath.Join(container, "a", "sub"),
					filepath.Join(container, "a", "sub.link"),
					filepath.Join(container, "a", "sub", "site", "_redirections"),
					filepath.Join(hostDir, "site", "_redirections")
			},
		},
		{
			name: "redirections linked into sibling folder",
			setup: func(t *testing.T, container, hostDir string) (string, string, string, string, string) {
				t.Helper()
				writeFiles(t, hostDir, map[string]string{
					"rules": "/old /host-secret temporary\n",
				})
				writeFiles(t, container, map[string]string{
					"site/page.txt":    "page",
					"shared/sub/rules": "/old /container temporary\n",
				})
				link(t, "../shared/sub/rules", filepath.Join(container, "site"), "_redirections")
				link(t, hostDir, filepath.Join(container, "shared"), "sub.link")
				return "/site",
					filepath.Join(container, "shared", "sub"),
					filepath.Join(container, "shared", "sub.link"),
					filepath.Join(container, "shared", "sub", "rules"),
					filepath.Join(hostDir, "rules")
			},
		},
	}

	for _, tt := range redirectionsTests {
		t.Run(tt.name, func(t *testing.T) {
			const containerRulesBody = "/old /container temporary\n"

			hostDir := t.TempDir()
			container := t.TempDir()
			relSite, swapDir, swapLink, containerRules, hostRules := tt.setup(t, container, hostDir)
			containerInfo, err := os.Stat(containerRules)
			if err != nil {
				t.Fatal(err)
			}
			hostInfo, err := os.Stat(hostRules)
			if err != nil {
				t.Fatal(err)
			}

			pid, _ := otherRoot(t, container)
			servedPath := fmt.Sprintf("/proc/%d/root%s", pid, relSite)
			keepExchanging(t, swapDir, swapLink)

			var readOK, statOK, openOK atomic.Int64
			var wg sync.WaitGroup
			deadline := time.Now().Add(3 * time.Second)
			target := privatePath{location: servedPath, rulesDir: true}

			for range 4 {
				wg.Go(func() {
					s := &Server{Path: servedPath, ETagMaxSize: "5M", LogOutput: io.Discard}
					for i := 0; !t.Failed() && (i < 150 || ((readOK.Load() == 0 || statOK.Load() == 0 || openOK.Load() == 0) && time.Now().Before(deadline))); i++ {
						data, loaded, err := s.readRedirectionsFile()
						if loaded != nil && loaded.file != nil {
							loaded.file.Close()
						}
						if err == nil && loaded != nil {
							if string(data) != containerRulesBody {
								t.Errorf("readRedirectionsFile() body = %q, want %q", string(data), containerRulesBody)
								return
							}
							readOK.Add(1)
						}

						info, err := statPrivatePath(target)
						if err == nil {
							if os.SameFile(info, hostInfo) || !os.SameFile(info, containerInfo) {
								t.Errorf("statPrivatePath() matched host or unexpected file")
								return
							}
							statOK.Add(1)
						}

						opened, err := openPrivatePath(target, nil)
						if opened != nil && opened.file != nil {
							opened.file.Close()
						}
						if err == nil && opened != nil {
							if os.SameFile(opened.info, hostInfo) || !os.SameFile(opened.info, containerInfo) {
								t.Errorf("openPrivatePath() opened host or unexpected file")
								return
							}
							openOK.Add(1)
						}
					}
				})
			}
			wg.Wait()

			if !t.Failed() && (readOK.Load() == 0 || statOK.Load() == 0 || openOK.Load() == 0) {
				t.Errorf("operations succeeded read=%d stat=%d open=%d, want >0 for each", readOK.Load(), statOK.Load(), openOK.Load())
			}
		})
	}

	t.Run("served files and directory listings", func(t *testing.T) {
		const publicBody, hostSecret = "container public", "host secret"

		hostDir := t.TempDir()
		writeFiles(t, hostDir, map[string]string{
			"site/page.txt": hostSecret,
			"site/leak.txt": hostSecret,
		})

		container := t.TempDir()
		writeFiles(t, container, map[string]string{
			"a/sub/site/page.txt": publicBody,
		})
		link(t, hostDir, filepath.Join(container, "a"), "sub.link")

		pid, _ := otherRoot(t, container)
		servedPath := fmt.Sprintf("/proc/%d/root/a/sub/site", pid)
		addr := startSite(t, &Server{Path: servedPath})
		wantBody(t, addr, "/page.txt", publicBody)
		wantBody(t, addr, "/?output=plain-list", "page.txt\n")

		keepExchanging(t, filepath.Join(container, "a", "sub"), filepath.Join(container, "a", "sub.link"))

		client := &http.Client{
			Timeout:   3 * time.Second,
			Transport: &http.Transport{MaxIdleConnsPerHost: 8},
		}
		defer client.CloseIdleConnections()

		var pageOK, listOK atomic.Int64
		var wg sync.WaitGroup
		deadline := time.Now().Add(3 * time.Second)
		for range 8 {
			wg.Go(func() {
				for i := 0; !t.Failed() && (i < 150 || ((pageOK.Load() == 0 || listOK.Load() == 0) && time.Now().Before(deadline))); i++ {
					resp, err := client.Get("http://" + addr + "/page.txt")
					if err != nil {
						t.Errorf("GET /page.txt got no answer: %v", err)
						return
					}
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil {
						t.Errorf("unable to read GET /page.txt body: %v", err)
						return
					}
					if resp.StatusCode == http.StatusOK && string(body) == publicBody {
						pageOK.Add(1)
					} else if resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), hostSecret) {
						t.Errorf("GET /page.txt = %d %q, want 200 %q or 404 without secret", resp.StatusCode, body, publicBody)
						return
					}

					resp, err = client.Get("http://" + addr + "/?output=plain-list")
					if err != nil {
						t.Errorf("GET /?output=plain-list got no answer: %v", err)
						return
					}
					body, err = io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil {
						t.Errorf("unable to read GET /?output=plain-list body: %v", err)
						return
					}
					if resp.StatusCode == http.StatusOK && string(body) == "page.txt\n" {
						listOK.Add(1)
					} else if resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), "leak.txt") {
						t.Errorf("GET /?output=plain-list = %d %q, want 200 %q or 404 without leak.txt", resp.StatusCode, body, "page.txt\n")
						return
					}
				}
			})
		}
		wg.Wait()

		if !t.Failed() && (pageOK.Load() == 0 || listOK.Load() == 0) {
			t.Errorf("requests succeeded page=%d list=%d, want >0 for each", pageOK.Load(), listOK.Load())
		}
	})

	t.Run("validateServedFolder", func(t *testing.T) {
		hostDir := t.TempDir()
		writeFiles(t, hostDir, map[string]string{
			"site/page.txt": "readable host site",
		})

		container := t.TempDir()
		siteDir := filepath.Join(container, "a", "sub", "site")
		writeFiles(t, container, map[string]string{
			"a/sub/site/page.txt": "unreadable site",
		})
		link(t, hostDir, filepath.Join(container, "a"), "sub.link")

		pid, _ := otherRoot(t, container)
		if err := os.Chmod(siteDir, 0o000); err != nil {
			t.Fatal(err)
		}
		if f, err := os.Open(siteDir); err == nil {
			f.Close()
			_ = os.Chmod(siteDir, 0o755)
			t.Skip("this user can read a folder without read permission")
		}

		subDir := filepath.Join(container, "a", "sub")
		subLink := filepath.Join(container, "a", "sub.link")
		t.Cleanup(func() {
			for _, candidate := range []string{subDir, subLink} {
				if info, err := os.Lstat(candidate); err == nil && info.IsDir() {
					_ = os.Chmod(filepath.Join(candidate, "site"), 0o755)
				}
			}
		})

		servedPath := fmt.Sprintf("/proc/%d/root/a/sub/site", pid)
		keepExchanging(t, subDir, subLink)

		var rejected atomic.Int64
		var wg sync.WaitGroup
		deadline := time.Now().Add(2 * time.Second)
		for range 4 {
			wg.Go(func() {
				s := &Server{Path: servedPath}
				for i := 0; !t.Failed() && (i < 300 || time.Now().Before(deadline)); i++ {
					err := s.validateServedFolder()
					if err == nil {
						t.Errorf("validateServedFolder() = nil during concurrent ancestor swap, followed symlink to readable folder")
						return
					}
					msg := err.Error()
					if !strings.Contains(msg, "permission denied") && !strings.Contains(msg, "another process") && !strings.Contains(msg, "replaced") {
						t.Errorf("validateServedFolder() = %v, want permission denied, another-process refusal, or replaced error", err)
						return
					}
					rejected.Add(1)
				}
			})
		}
		wg.Wait()

		if !t.Failed() && rejected.Load() == 0 {
			t.Error("validateServedFolder() ran 0 rejected checks")
		}
	})
}

func TestServedFolderInAnotherProcessRoot(t *testing.T) {
	tests := []struct {
		name     string
		relSite  string
		lockPath func(container string) string
		wantList string
		isFile   bool
	}{
		{
			name:     "the container root itself",
			relSite:  "",
			wantList: "old/\npage.txt\n",
		},
		{
			name:    "execute-only container root",
			relSite: "/site",
			lockPath: func(container string) string {
				return container
			},
			wantList: "page.txt\n",
		},
		{
			name:    "execute-only ancestor above served folder",
			relSite: "/restricted/site",
			lockPath: func(container string) string {
				return filepath.Join(container, "restricted")
			},
			wantList: "page.txt\n",
		},
		{
			name:    "regular file rejected as not a directory",
			relSite: "/page.txt",
			isFile:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := t.TempDir()
			if tt.isFile {
				writeFiles(t, container, map[string]string{"page.txt": "page"})
			} else {
				writeFiles(t, filepath.Join(container, filepath.FromSlash(tt.relSite)), map[string]string{"page.txt": "page"})
			}

			pid, _ := otherRoot(t, container)
			if tt.lockPath != nil {
				locked := tt.lockPath(container)
				if err := os.Chmod(locked, 0o111); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(locked, 0o755) })
				if f, err := os.Open(locked); err == nil {
					f.Close()
					t.Skip("this user can read a folder without read permission")
				}
			}

			servedPath := fmt.Sprintf("/proc/%d/root%s", pid, tt.relSite)
			if tt.isFile {
				err := (&Server{Path: servedPath}).validateServedFolder()
				if err == nil || !strings.Contains(err.Error(), "not a directory") {
					t.Errorf("validateServedFolder(%q) = %v, want not a directory error", servedPath, err)
				}
				return
			}

			s := &Server{Path: servedPath, Port: 5000, ETagMaxSize: "5M", LogOutput: io.Discard}
			if err := s.Validate(); err != nil {
				t.Fatalf("Validate(%q) = %v, want nil", servedPath, err)
			}
			addr := startSite(t, s)
			wantBody(t, addr, "/page.txt", "page")
			wantBody(t, addr, "/?output=plain-list", tt.wantList)
		})
	}

	t.Run("swapping served folder with symlink", func(t *testing.T) {
		swapTests := []struct {
			name         string
			lockSite     bool
			linkToHost   bool
			wantAccepted bool
		}{
			{
				name:         "relative link inside container",
				wantAccepted: true,
			},
			{
				name:       "full-path link to host folder",
				lockSite:   true,
				linkToHost: true,
			},
		}

		for _, tt := range swapTests {
			t.Run(tt.name, func(t *testing.T) {
				container := t.TempDir()
				writeFiles(t, container, map[string]string{
					"site/page.txt":  "public",
					"other/page.txt": "other",
				})
				linkTarget := "other"
				if tt.linkToHost {
					hostDir := t.TempDir()
					writeFiles(t, hostDir, map[string]string{"page.txt": "readable host site"})
					linkTarget = hostDir
				}
				link(t, linkTarget, container, "site.link")

				pid, _ := otherRoot(t, container)
				siteDir := filepath.Join(container, "site")
				siteLink := filepath.Join(container, "site.link")
				if tt.lockSite {
					if err := os.Chmod(siteDir, 0o000); err != nil {
						t.Fatal(err)
					}
					if f, err := os.Open(siteDir); err == nil {
						f.Close()
						_ = os.Chmod(siteDir, 0o755)
						t.Skip("this user can read a folder without read permission")
					}
					t.Cleanup(func() {
						for _, candidate := range []string{siteDir, siteLink} {
							if info, err := os.Lstat(candidate); err == nil && info.IsDir() {
								_ = os.Chmod(candidate, 0o755)
							}
						}
					})
				}

				servedPath := fmt.Sprintf("/proc/%d/root/site", pid)
				keepExchanging(t, siteDir, siteLink)

				var observed atomic.Int64
				var wg sync.WaitGroup
				deadline := time.Now().Add(2 * time.Second)
				for range 4 {
					wg.Go(func() {
						s := &Server{Path: servedPath}
						for i := 0; !t.Failed() && (i < 300 || time.Now().Before(deadline)); i++ {
							err := s.validateServedFolder()
							if tt.wantAccepted {
								if err != nil {
									if !strings.Contains(err.Error(), "replaced") {
										t.Errorf("validateServedFolder() = %v, want nil or replaced error", err)
										return
									}
									continue
								}
								observed.Add(1)
								continue
							}

							if err == nil {
								t.Errorf("validateServedFolder() = nil during concurrent leaf swap, followed symlink to readable folder")
								return
							}
							msg := err.Error()
							if !strings.Contains(msg, "permission denied") && !strings.Contains(msg, "another process") && !strings.Contains(msg, "replaced") {
								t.Errorf("validateServedFolder() = %v, want permission denied, another-process refusal, or replaced error", err)
								return
							}
							observed.Add(1)
						}
					})
				}
				wg.Wait()

				if !t.Failed() && observed.Load() == 0 {
					t.Error("validateServedFolder() recorded 0 expected outcomes during concurrent leaf swaps")
				}
			})
		}
	})
}

// Rejected reloads and private-file checks must never follow an out-of-root
// _redirections link inside another process's root onto host files or leak
// open file descriptors across repeated rejected reloads.
func TestRejectedReloadDoesNotOpenHostFilesLinkedFromAnotherProcessRoot(t *testing.T) {
	openFDTargets := func(t *testing.T) []string {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("the open files of a process can't be listed: %v", err)
		}
		targets := make([]string, 0, len(entries))
		for _, entry := range entries {
			if target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); err == nil {
				targets = append(targets, target)
			}
		}
		return targets
	}

	climbToHost := func(abs string) string {
		return strings.Repeat("../", 12) + strings.TrimPrefix(abs, "/")
	}

	t.Run("repeated rejected reloads with full-path links to host files", func(t *testing.T) {
		const reloads = 20
		hostDir := t.TempDir()
		hostFiles := make([]string, reloads)
		for i := range reloads {
			name := fmt.Sprintf("host-secret-%d.txt", i)
			writeFiles(t, hostDir, map[string]string{name: "host secret\n"})
			hostFiles[i] = filepath.Join(hostDir, name)
		}

		container := t.TempDir()
		siteDir := filepath.Join(container, "site")
		writeFiles(t, siteDir, map[string]string{
			"page.txt":      "page",
			"_redirections": "/old /theirs temporary\n",
		})
		pid, _ := otherRoot(t, container)
		servedPath := fmt.Sprintf("/proc/%d/root/site", pid)

		var logged serverLog
		load := func(s *Server) error {
			s.Path, s.Port, s.ETagMaxSize, s.LogOutput = servedPath, 5000, "5M", &logged
			if err := s.Validate(); err != nil {
				return err
			}
			return s.LoadRedirectionsIfEnabled()
		}

		first, site := &Server{}, &reloadable{}
		if err := load(first); err != nil {
			t.Fatal(err)
		}
		if err := site.use(first); err != nil {
			t.Fatal(err)
		}

		before := len(openFDTargets(t))
		for _, target := range hostFiles {
			relink(t, target, siteDir, "_redirections")
			earlier := len(logged.String())
			site.reload(load, nil)
			if text := logged.String()[earlier:]; !strings.Contains(text, "Reload not applied") {
				t.Fatalf("reload with link to %q logged %q, want Reload not applied", target, text)
			}
		}

		afterTargets := openFDTargets(t)
		for _, target := range afterTargets {
			if strings.HasPrefix(target, hostDir+string(filepath.Separator)) {
				t.Errorf("server kept host file %q open after rejected reloads", target)
			}
		}
		if after := len(afterTargets); after > before+reloads/4 {
			t.Errorf("repeated rejected reloads left %d open files after %d before, want no file per reload", after, before)
		}
	})

	t.Run("privateFiles does not follow out-of-root redirections link onto host", func(t *testing.T) {
		hostDir := t.TempDir()
		writeFiles(t, hostDir, map[string]string{"404.html": "our host 404"})
		host404 := filepath.Join(hostDir, "404.html")
		host404Info, err := os.Stat(host404)
		if err != nil {
			t.Fatal(err)
		}

		container := t.TempDir()
		siteDir := filepath.Join(container, "site")
		writeFiles(t, siteDir, map[string]string{"page.txt": "page"})
		pid, _ := otherRoot(t, container)

		s := &Server{
			Path:               fmt.Sprintf("/proc/%d/root/site", pid),
			CustomNotFoundPage: host404,
		}
		addr := startSite(t, s)

		for _, tt := range []struct {
			name   string
			target string
		}{
			{name: "full-path link", target: host404},
			{name: "relative link stepping back past container root", target: climbToHost(host404)},
		} {
			t.Run(tt.name, func(t *testing.T) {
				relink(t, tt.target, siteDir, "_redirections")
				if isAnyOf(host404Info, s.privateFiles()) {
					t.Errorf("privateFiles() included host file %q via %s _redirections link", host404, tt.name)
				}
				if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "our host 404" {
					t.Errorf("GET /missing = %d %q, want 404 %q", got.status, got.body, "our host 404")
				}
			})
		}
	})
}

// The link to the root of this process, or of another process with the same
// files, reads "/" and leads nowhere else: links with full paths on the way to
// the served folder and inside it are followed, and re-pointing a link in
// --path takes effect without a restart.
func TestFolderGivenThroughTheRootOfThisProcessKeepsItsLinks(t *testing.T) {
	samePID, _ := waiting(t, "/")

	tests := []struct {
		name   string
		prefix string
	}{
		{name: "plain path"},
		{name: "through /proc/self/root", prefix: "/proc/self/root"},
		{name: "through another process with the same files", prefix: fmt.Sprintf("/proc/%d/root", samePID)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			v1 := filepath.Join(parent, "v1")
			v2 := filepath.Join(parent, "v2")
			writeFiles(t, v1, map[string]string{"page.txt": "first"})
			writeFiles(t, v2, map[string]string{"page.txt": "second"})
			link(t, filepath.Join(v1, "page.txt"), v1, "absolute.txt")
			link(t, v1, parent, "current")

			addr := startSite(t, &Server{Path: tt.prefix + filepath.Join(parent, "current")})

			wantBody(t, addr, "/page.txt", "first")
			wantBody(t, addr, "/absolute.txt", "first")

			relink(t, v2, parent, "current")
			wantBody(t, addr, "/page.txt", "second")
		})
	}
}

// While the process of a container ends, the system still reads its link to
// the root, as "/", for a moment in which it no longer follows it.
func TestFolderOfAContainerThatEndsIsNotTakenFromThisOne(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "this container"})
	container := t.TempDir()
	writeFiles(t, filepath.Join(container, served), map[string]string{"page.txt": "that container"})

	for round := 0; round < 60 && !t.Failed(); round++ {
		pid, stop := otherRoot(t, container)
		addr := startSite(t, &Server{Path: fmt.Sprintf("/proc/%d/root%s", pid, served)})

		var theirs atomic.Int64
		ended := make(chan struct{})
		var visitors sync.WaitGroup
		for range 16 {
			visitors.Go(func() {
				for {
					got, err := send(addr, http.MethodGet, "/page.txt")
					if err != nil {
						t.Errorf("GET /page.txt in round %d got no answer: %v", round, err)
						return
					}
					switch got.body {
					case "this container":
						t.Errorf("GET /page.txt in round %d = %d %q, want the file of that container, a 404 or an error", round, got.status, got.body)
						return
					case "that container":
						theirs.Add(1)
					}

					select {
					case <-ended:
						return
					default:
					}
				}
			})
		}

		// The container ends while visitors get its file.
		for waited := time.Now(); theirs.Load() < 16 && !t.Failed(); runtime.Gosched() {
			if time.Since(waited) > 10*time.Second {
				t.Errorf("GET /page.txt in round %d got the file of that container %d times in 10 seconds, want 16", round, theirs.Load())
			}
		}
		stop()
		close(ended)
		visitors.Wait()
	}
}

// The container ends while a server starts, which looks its folder up for the
// first time: after that, it keeps where the folder was.
func TestFolderOfAContainerThatEndsAsTheServerStartsIsNotTakenFromThisOne(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "this container"})
	container := t.TempDir()
	writeFiles(t, filepath.Join(container, served), map[string]string{"page.txt": "that container"})

	for round := 0; round < 60 && !t.Failed(); round++ {
		pid, stop := otherRoot(t, container)
		path := fmt.Sprintf("/proc/%d/root%s", pid, served)

		var found atomic.Int64
		ended := make(chan struct{})
		var servers sync.WaitGroup
		for range 16 {
			servers.Go(func() {
				for {
					keptLinks.Clear()
					root, _, release, err := evalSetting(path, true)
					release()
					if err == nil && root == served {
						t.Errorf("the path of the folder of that container led to %q in round %d, a folder of this one", root, round)
						return
					}
					found.Add(1)

					select {
					case <-ended:
						return
					default:
					}
				}
			})
		}
		for found.Load() < 16 && !t.Failed() {
			runtime.Gosched()
		}
		stop()
		close(ended)
		servers.Wait()
	}
}

// waiting starts a process that works in folder and does nothing. It returns the
// number of the process and a function that stops it at once.
func waiting(t *testing.T, folder string) (int, func()) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	cmd.Dir = folder
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	t.Cleanup(stop)
	return cmd.Process.Pid, stop
}

// waitingAs is waiting for a process that gets the number pid, which one that
// ended had. It needs a process that numbers those it starts on its own.
func waitingAs(t *testing.T, pid int, folder string) {
	t.Helper()

	for range 50 {
		if err := os.WriteFile("/proc/sys/kernel/ns_last_pid", []byte(strconv.Itoa(pid-1)), 0o644); err != nil {
			t.Skipf("the number of the next process can't be chosen here: %v", err)
		}
		if got, _ := waiting(t, folder); got == pid {
			return
		}
	}
	t.Skipf("no new process got the number %d", pid)
}

// The system gives the number of a process that ended to a new one, here a
// process that has the root folder of the server: the path of the served
// folder and of the page then leads to the server's own folder of that name.
func TestFolderOfAProcessThatEndedIsNotTakenFromOneWithItsNumber(t *testing.T) {
	// Processes that are numbered on their own get a number again soon.
	if !inOwnMounts(t, "--pid", "--fork", "--mount-proc") {
		return
	}

	for name, tt := range map[string]struct {
		// The process has a root folder of its own, not the one of the server.
		container bool

		page             bool
		visited          bool
		disableRedirects bool

		// The path given is a link, pointed at the process after startup.
		later bool
	}{
		"a container with the custom 404 page, visited before it ended":           {container: true, page: true, visited: true},
		"a container that nobody visited before it ended":                         {container: true},
		"a container that nobody visited before it ended, with redirections off":  {container: true, disableRedirects: true},
		"a container of a later version, visited before it ended":                 {container: true, visited: true, later: true},
		"a process outside containers, visited before it ended":                   {visited: true},
		"a process outside containers that nobody visited":                        {},
		"a process outside containers that nobody visited, with redirections off": {disableRedirects: true},
	} {
		t.Run(name, func(t *testing.T) {
			served := newSite(t, map[string]string{"page.txt": "this container", "404.html": "our page"})
			content, pid, stop := "this container", 0, func() {}
			if tt.container {
				content = "that container"
				container := t.TempDir()
				writeFiles(t, filepath.Join(container, served), map[string]string{"page.txt": content, "404.html": "their page"})
				pid, stop = otherRoot(t, container)
			} else {
				pid, stop = waiting(t, "/")
			}

			theirs := fmt.Sprintf("/proc/%d/root%s", pid, served)
			s := &Server{Path: theirs, DisableRedirects: tt.disableRedirects}
			if tt.page {
				s.CustomNotFoundPage = filepath.Join(s.Path, "404.html")
			}
			if tt.later {
				link(t, "served", filepath.Dir(served), "current")
				s.Path = filepath.Join(filepath.Dir(served), "current")
			}
			addr := startSite(t, s)
			if tt.later {
				relink(t, theirs, filepath.Dir(served), "current")
			}

			if tt.visited {
				wantBody(t, addr, "/page.txt", content)
			}
			if tt.page {
				if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "their page" {
					t.Fatalf("GET /missing = %d %q, want 404 with the page of that container", got.status, got.body)
				}
			}

			wantGone := func(when string) {
				t.Helper()
				if got := get(t, addr, "/page.txt"); got.status == http.StatusOK || strings.Contains(got.body, "container") {
					t.Errorf("GET /page.txt %s = %d %q, want a 404 or an error", when, got.status, got.body)
				}
				if tt.page {
					if got := get(t, addr, "/missing"); got.status < http.StatusBadRequest || strings.Contains(got.body, "our page") || (got.status == http.StatusNotFound && got.body != "their page") {
						t.Errorf("GET /missing %s = %d %q, want 404 with %q or an error without host content", when, got.status, got.body, "their page")
					}
				} else if got := get(t, addr, "/missing"); got.status < http.StatusBadRequest || strings.Contains(got.body, "page") {
					t.Errorf("GET /missing %s = %d %q, want the plain 404 or an error", when, got.status, got.body)
				}
			}
			stop()
			if tt.visited {
				wantGone("after that process ended")
			}
			waitingAs(t, pid, "/")
			wantGone("after another process got its number")
		})
	}
}

// The process ends in the middle of a reload: after the server looked up the
// served folder, and before it reads the rules. A lease on the stylesheet, which
// it opens in between, makes it wait there for as long as the test needs.
func TestReloadTakesNoRulesFromElsewhereOnceTheProcessOfTheServedFolderEnded(t *testing.T) {
	if !inOwnMounts(t, "--pid", "--fork", "--mount-proc") {
		return
	}

	for name, tt := range map[string]struct {
		// The process has a root folder of its own, not the one of the server.
		container bool

		// Serve the root folder of the container directly, with no folder below it.
		atRoot bool

		// Another process gets its number, and the path leads to the folder ours.
		reused bool
	}{
		"a container whose number a process outside containers gets":             {container: true, reused: true},
		"the root of a container whose number a process outside containers gets": {container: true, atRoot: true, reused: true},
		"a container whose number nobody gets":                                   {container: true},
		"a process whose number one that works elsewhere gets":                   {reused: true},
	} {
		t.Run(name, func(t *testing.T) {
			ours := newSite(t, map[string]string{"_redirections": "/old /ours temporary\n"})
			files := map[string]string{
				"_redirections": "/old /first temporary\n",
				"page.txt":      "page",
				"theme.css":     "body {}",
			}

			var theirs, path string
			var pid int
			var stop func()
			if tt.container {
				container := t.TempDir()
				if tt.atRoot {
					theirs = container
					writeFiles(t, theirs, files)
					pid, stop = otherRoot(t, container)
					path = fmt.Sprintf("/proc/%d/root", pid)
				} else {
					theirs = filepath.Join(container, ours)
					writeFiles(t, theirs, files)
					pid, stop = otherRoot(t, container)
					path = fmt.Sprintf("/proc/%d/root%s", pid, ours)
				}
			} else {
				theirs = newSite(t, files)
				pid, stop = waiting(t, filepath.Dir(theirs))
				path = fmt.Sprintf("/proc/%d/cwd/served", pid)
			}

			var logged serverLog
			load := func(path string) func(*Server) error {
				return func(s *Server) error {
					s.Path, s.CustomCSS = path, path+"/theme.css"
					s.Port, s.ETagMaxSize, s.LogOutput = 5000, "5M", &logged
					if err := s.Validate(); err != nil {
						return err
					}
					return s.LoadRedirectionsIfEnabled()
				}
			}
			reload := func(site *reloadable, path, outcome string) {
				t.Helper()

				earlier := len(logged.String())
				site.reload(load(path), nil)
				if text := logged.String()[earlier:]; !strings.Contains(text, outcome) {
					t.Errorf("a reload with the path %q logged %q, want %q", path, text, outcome)
				}
			}

			first, site := &Server{}, &reloadable{}
			if err := load(path)(first); err != nil {
				t.Fatal(err)
			}
			if err := site.use(first); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(site)
			t.Cleanup(ts.Close)
			addr := ts.Listener.Addr().String()

			wantRedirect := func(when, want string) {
				t.Helper()
				if got := get(t, addr, "/old"); got.header.Get("Location") != want {
					t.Errorf("GET /old %s = %d to %q, want a redirect to %q", when, got.status, got.header.Get("Location"), want)
				}
			}
			wantList := "page.txt\ntheme.css\n"
			if tt.atRoot {
				wantList = "old/\n" + wantList
			}
			wantHidden := func(names ...string) {
				t.Helper()
				for _, name := range names {
					wantNotFound(t, addr, "/"+name)
				}
				wantBody(t, addr, "/?output=plain-list", wantList)
			}
			wantRedirect("after startup", "/first")

			// The rules get a public name before new ones take their place.
			rules := filepath.Join(theirs, "_redirections")
			if err := os.Rename(rules, filepath.Join(theirs, "first.txt")); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, theirs, map[string]string{"_redirections": "/old /second temporary\n"})
			if err := os.Link(rules, filepath.Join(theirs, "second.txt")); err != nil {
				t.Fatal(err)
			}
			reload(site, path, "Reload applied")
			wantRedirect("after a reload while the process runs", "/second")
			wantHidden("first.txt", "second.txt")

			holder, err := os.OpenFile(filepath.Join(theirs, "theme.css"), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			lease := func(command int, kind uintptr) (uintptr, syscall.Errno) {
				held, _, errno := syscall.Syscall(syscall.SYS_FCNTL, holder.Fd(), uintptr(command), kind)
				return held, errno
			}
			giveUp := sync.OnceFunc(func() {
				lease(syscall.F_SETLEASE, syscall.F_UNLCK)
				holder.Close()
			})
			t.Cleanup(giveUp)
			if _, errno := lease(syscall.F_SETLEASE, syscall.F_WRLCK); errno != 0 {
				t.Skipf("no lease can be taken on a file here: %v", errno)
			}

			var reloading sync.WaitGroup
			reloading.Go(func() { reload(site, path, "Reload not applied") })
			// The system wants the lease back once the server opens the file.
			for asked := time.Now(); ; time.Sleep(time.Millisecond) {
				if held, _ := lease(syscall.F_GETLEASE, 0); held != syscall.F_WRLCK {
					break
				}
				if time.Since(asked) > 10*time.Second {
					t.Fatal("the reload did not open the stylesheet in 10 seconds")
				}
			}
			stop()
			if tt.reused {
				waitingAs(t, pid, filepath.Dir(ours))
			}
			giveUp()
			reloading.Wait()
			wantRedirect("after the reload during which the process ended", "/second")
			reload(site, path, "Reload not applied")
			wantRedirect("after another reload", "/second")
			if tt.reused {
				oursRules := filepath.Join(ours, "_redirections")
				oursRulesInfo, err := os.Stat(oursRules)
				if err != nil {
					t.Fatal(err)
				}
				if isAnyOf(oursRulesInfo, site.running.privateFiles()) {
					t.Errorf("privateFiles() included reused process's rules %q after rejected reload", oursRules)
				}
				if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
					for _, entry := range entries {
						if fdInfo, err := os.Stat(filepath.Join("/proc/self/fd", entry.Name())); err == nil && os.SameFile(fdInfo, oursRulesInfo) {
							t.Errorf("server opened reused process's rules %q during rejected reload", oursRules)
						}
					}
				}
			}

			// The same folder by a path that needs no process.
			reload(site, theirs, "Reload applied")
			wantRedirect("after a reload with the path of the folder itself", "/second")
			wantHidden("first.txt", "second.txt")
		})
	}
}

// The custom 404 page is given by the folder that a process works in, and the
// process that gets its number works in another one.
func TestCustomNotFoundPageOfAProcessThatEndedIsNotTakenFromOneWithItsNumber(t *testing.T) {
	if !inOwnMounts(t, "--pid", "--fork", "--mount-proc") {
		return
	}

	served := newSite(t, map[string]string{"page.txt": "page"})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"pages/404.html": "custom page", "private/404.html": "private content"})
	pid, stop := waiting(t, filepath.Join(parent, "pages"))
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: fmt.Sprintf("/proc/%d/cwd/404.html", pid)})
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Fatalf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
	}

	stop()
	waitingAs(t, pid, filepath.Join(parent, "private"))

	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Errorf("GET /missing after another process got the number = %d %q, want 404 with the startup custom page", got.status, got.body)
	}
}

// A mount or, where letter case makes no difference, another spelling gives the
// served folder a second path without any link.
func TestCustomNotFoundPageByAnotherPathOfTheServedFolderStaysPublic(t *testing.T) {
	served := newSite(t, map[string]string{"404.html": "custom page"})
	writeFiles(t, filepath.Dir(served), map[string]string{"private.html": outsideContent})

	// otherRoot leaves this root folder at /old of the new one.
	pid, _ := otherRoot(t, t.TempDir())
	other := fmt.Sprintf("/proc/%d/root/old%s", pid, served)
	if _, err := os.Stat(other); err != nil {
		t.Skipf("the served folder has no second path here: %v", err)
	}
	s := &Server{Path: served, CustomNotFoundPage: filepath.Join(other, "404.html")}
	addr := startSite(t, s)
	if got := get(t, addr, "/missing"); got.body != "custom page" {
		t.Fatalf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
	}

	if err := os.Remove(filepath.Join(served, "404.html")); err != nil {
		t.Fatal(err)
	}
	link(t, "../private.html", served, "404.html")

	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Errorf("GET /missing = %d %q, want 404 with the startup custom page", got.status, got.body)
	}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "outside the served folder") {
		t.Errorf("Validate() = %v, want an error that a link leads outside the served folder", err)
	}
}

// inOwnMounts runs the test that calls it once more, in a process with mounts
// of its own where it can mount folders, and reports there that it is so. In
// the first process it passes the outcome on, and the caller returns. The
// process also gets what more gives the unshare program.
func inOwnMounts(t *testing.T, more ...string) bool {
	t.Helper()

	unshare := append([]string{"unshare", "--user", "--map-root-user", "--mount"}, more...)
	return inAnotherProcess(t, unshare, "mount", "-t", "tmpfs", "none", t.TempDir())
}

// inAnotherProcess is inOwnMounts for a process that program starts. The test is
// skipped if program can't run trial.
func inAnotherProcess(t *testing.T, program []string, trial ...string) bool {
	t.Helper()

	const marker = "HTTP_SERVER_TEST_IN_OWN_MOUNTS"
	if os.Getenv(marker) != "" {
		return true
	}

	run := func(args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), program[0], slices.Concat(program[1:], args)...)
	}
	if out, err := run(trial...).CombinedOutput(); err != nil {
		t.Skipf("no process like that can run here: %v: %s", err, out)
	}

	cmd := run(os.Args[0], "-test.run", "^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), marker+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("in another process: %v\n%s", err, out)
		return false
	}

	for _, skipped := range regexp.MustCompile(`(?m)^ *--- SKIP: (\S+) `).FindAllSubmatch(out, -1) {
		skip := func(t *testing.T) { t.Skipf("in another process:\n%s", out) }
		if part, ok := strings.CutPrefix(string(skipped[1]), t.Name()+"/"); ok {
			t.Run(part, skip)
		} else {
			skip(t)
		}
	}
	return false
}

// mountAt runs the mount program with args, and takes the mount at point away
// when the test ends.
func mountAt(t *testing.T, point string, args ...string) {
	t.Helper()

	if out, err := exec.CommandContext(t.Context(), "mount", append(args, point)...).CombinedOutput(); err != nil {
		t.Fatalf("unable to mount at %q: %v: %s", point, err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("umount", point).CombinedOutput(); err != nil {
			t.Errorf("unable to take away the mount at %q: %v: %s", point, err, out)
		}
	})
}

// The served folder and the page are on volumes of their own, as in Kubernetes,
// and the page is behind links there that lead to the version in use.
func TestCustomNotFoundPageOnAnotherFileSystemFollowsItsLinks(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	served := t.TempDir()
	mountAt(t, served, "-t", "tmpfs", "none")
	volume := filepath.Join(filepath.Dir(served), "config")
	if err := os.Mkdir(volume, 0o755); err != nil {
		t.Fatal(err)
	}
	mountAt(t, volume, "-t", "tmpfs", "none")
	writeFiles(t, volume, map[string]string{"..v1/404.html": "first page", "..v2/404.html": "second page"})
	link(t, "..v1", volume, "..data")
	link(t, "..data/404.html", volume, "404.html")
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: filepath.Join(volume, "404.html")})

	for _, version := range []string{"..v1", "..v2"} {
		relink(t, version, volume, "..data")
		if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "first page" {
			t.Errorf("GET /missing with %s = %d %q, want 404 with %q", version, got.status, got.body, "first page")
		}
	}

	reloaded := startSite(t, &Server{Path: served, CustomNotFoundPage: filepath.Join(volume, "404.html")})
	if got := get(t, reloaded, "/missing"); got.status != http.StatusNotFound || got.body != "second page" {
		t.Errorf("GET /missing after reload with ..v2 = %d %q, want 404 with %q", got.status, got.body, "second page")
	}
}

// hideMounts keeps this process, which needs mounts of its own, from learning
// about them: without /proc, or with a /proc that leaves the number of the mount
// out of what it tells about an open file, as the gVisor sandbox does.
func hideMounts(t *testing.T, withoutProc bool) {
	t.Helper()

	folder := "/proc"
	if !withoutProc {
		folder = "/proc/self/fdinfo"
	}
	coverFor(t, folder, "none", "tmpfs", 0)
	if withoutProc {
		return
	}
	for number := range 1000 {
		if err := os.WriteFile(filepath.Join(folder, strconv.Itoa(number)), []byte("pos:\t0\nflags:\t02\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
}

// coverFor mounts source at point until the test ends, by the system itself: the
// mount program needs /proc.
func coverFor(t *testing.T, point, source, fileSystem string, flags uintptr) {
	t.Helper()

	if err := syscall.Mount(source, point, fileSystem, flags, ""); err != nil {
		t.Skipf("nothing can be mounted at %q here: %v", point, err)
	}
	t.Cleanup(func() {
		if err := syscall.Unmount(point, syscall.MNT_DETACH); err != nil {
			t.Errorf("unable to take away the mount at %q: %v", point, err)
		}
	})
}

// Some containers have no /proc, and the /proc of some sandboxes tells nothing
// about mounts. Links are then judged by where they are alone.
func TestCustomNotFoundPageWhereTheSystemTellsNothingAboutMounts(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	const custom, private = "custom page", "private content"
	tests := []struct {
		name string
		page string

		// How the page is refused at startup, or nothing if it is sent.
		refused string
	}{
		{name: "a page outside", page: "errors/404.html"},
		{name: "a page outside, by a path with a step back", page: "site/../errors/404.html"},
		{name: "a page of a ConfigMap", page: "config/404.html"},
		{name: "a page behind a link outside to its folder", page: "pages/404.html"},
		{name: "a page inside", page: "site/404.html"},
		{name: "a page inside behind a link outside", page: "inside.html"},
		{name: "a page behind a link inside to a file outside", page: "site/leaving.html", refused: "outside the served folder"},
		{name: "a page behind a link inside, by another path of the served folder", page: "same/leaving.html", refused: "outside the served folder"},
		{name: "a page behind a link outside to a link inside", page: "detour.html", refused: "outside the served folder"},
		{name: "a page behind a link inside to a private file", page: "site/hidden/404.html", refused: "hidden from visitors"},
	}

	for hidden, withoutProc := range map[string]bool{"no /proc": true, "no number of a mount": false} {
		for _, tt := range tests {
			t.Run(hidden+", "+tt.name, func(t *testing.T) {
				parent := t.TempDir()
				writeFiles(t, parent, map[string]string{
					"site/404.html":                custom,
					"site/.http-server.d/404.html": private,
					"same/empty.txt":               "",
					"errors/404.html":              custom,
					"config/..v1/404.html":         custom,
					"private.html":                 private,
				})
				link(t, "..v1", parent, "config/..data")
				link(t, "..data/404.html", parent, "config/404.html")
				link(t, "errors", parent, "pages")
				link(t, "site/404.html", parent, "inside.html")
				link(t, "../private.html", parent, "site/leaving.html")
				link(t, "site/leaving.html", parent, "detour.html")
				link(t, ".http-server.d", parent, "site/hidden")
				mountAt(t, filepath.Join(parent, "same"), "--bind", filepath.Join(parent, "site"))
				hideMounts(t, withoutProc)

				s := &Server{
					Path:               filepath.Join(parent, "site"),
					CustomNotFoundPage: parent + "/" + tt.page,
					ConfigFilePrefix:   ".http-server",
					Port:               5000,
					ETagMaxSize:        "5M",
					LogOutput:          io.Discard,
				}
				if tt.refused != "" {
					if err := s.Validate(); err == nil || !strings.Contains(err.Error(), tt.refused) {
						t.Errorf("Validate() = %v, want an error with %q", err, tt.refused)
					}
					return
				}

				addr := startSite(t, s)
				if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != custom {
					t.Errorf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
				}
			})
		}
	}
}

// Linux gives the links in /sys no size, as it does those of /proc to the
// folders of a process, but without /proc a link can only lead where it reads.
func TestCustomNotFoundPageBehindALinkWithoutASizeIsSentWithoutProc(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	const linked = "/sys/class/net/lo"
	folder, err := filepath.EvalSymlinks(linked)
	if err != nil {
		t.Skipf("there is no link in /sys here: %v", err)
	}
	if info, err := os.Lstat(linked); err != nil || info.Size() != 0 {
		t.Skipf("the link %q has a size here: %v", linked, err)
	}
	mountAt(t, folder, "-t", "tmpfs", "none")
	writeFiles(t, folder, map[string]string{"404.html": "custom page"})
	served := newSite(t, map[string]string{"page.txt": "page"})
	hideMounts(t, true)

	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: linked + "/404.html"})
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Errorf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
	}
}

// A file system can ignore letter case, and the page is given in another case
// than the folder and the file have.
func TestCustomNotFoundPageGivenInAnotherLetterCaseIsSent(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	for name, withoutProc := range map[string]bool{"with /proc": false, "without /proc": true} {
		t.Run(name, func(t *testing.T) {
			served := newSite(t, map[string]string{"page.txt": "page"})
			pages := filepath.Join(filepath.Dir(served), "pages")
			if err := os.Mkdir(pages, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mount("none", pages, "tmpfs", 0, "casefold=utf8-12.1.0"); err != nil {
				t.Skipf("no file system that ignores letter case can be mounted here: %v", err)
			}
			t.Cleanup(func() { syscall.Unmount(pages, 0) })
			if out, err := exec.CommandContext(t.Context(), "chattr", "+F", pages).CombinedOutput(); err != nil {
				t.Skipf("no folder can be made to ignore letter case here: %v: %s", err, out)
			}
			writeFiles(t, pages, map[string]string{"Errors/404.html": "custom page"})
			if withoutProc {
				hideMounts(t, true)
			}

			addr := startSite(t, &Server{Path: served, CustomNotFoundPage: filepath.Join(pages, "errors", "404.HTML")})
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Errorf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
			}
		})
	}
}

// Docker mounts the file that was there as the container started. The system
// calls that file deleted once an editor puts a new one in its place.
func TestCustomNotFoundPageMountedAsAFileIsSentAfterItWasReplaced(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	served := newSite(t, map[string]string{"page.txt": "page"})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"host.html": "custom page", "new.html": "new page", "404.html": ""})
	page := filepath.Join(parent, "404.html")
	mountAt(t, page, "--bind", filepath.Join(parent, "host.html"))
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: page})

	if err := os.Rename(filepath.Join(parent, "new.html"), filepath.Join(parent, "host.html")); err != nil {
		t.Fatal(err)
	}
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Errorf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
	}
}

// Someone who can write to the served folder keeps pointing a link there at
// another thing that a process has open. Files that stay open would add up until
// the server can't open any more.
func TestLinksToWhatAProcessHasOpenLeaveNothingOpen(t *testing.T) {
	const links = 40
	openFiles := func(t *testing.T) int {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("the open files of a process can't be listed: %v", err)
		}
		return len(entries)
	}

	// The link to something that is gone does not read as its path.
	openGone := func(create func(string) error) func() (*os.File, error) {
		return func() (*os.File, error) {
			gone := filepath.Join(t.TempDir(), "gone")
			if err := create(gone); err != nil {
				return nil, err
			}
			defer os.Remove(gone)
			return os.Open(gone)
		}
	}
	openFile := openGone(func(name string) error { return os.WriteFile(name, []byte("gone"), 0o644) })
	openDir := openGone(func(name string) error { return os.Mkdir(name, 0o755) })

	tests := []struct {
		name         string
		path         string
		repointLater bool
		replaced     string
		open         func() (*os.File, error)
		target       string
	}{
		{name: "a file, as a link to a file", replaced: "page.txt", open: openFile, target: "/page.txt"},
		{name: "a folder, as a link to a folder", replaced: "docs", open: openDir, target: "/docs/page.txt"},
		{name: "a link in the served folder that --path names, as a link to a folder", path: "html", replaced: "html", open: openDir, target: "/page.txt"},
		{name: "a link that --path names, re-pointed after startup to a link in the served folder", repointLater: true, replaced: "html", open: openDir, target: "/page.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served := newSite(t, map[string]string{"page.txt": "page", "docs/page.txt": "page"})
			link(t, ".", served, "html")
			servedPath := filepath.Join(served, tt.path)
			if tt.repointLater {
				parent := filepath.Dir(served)
				link(t, served, parent, "current")
				servedPath = filepath.Join(parent, "current")
			}
			addr := startSite(t, &Server{Path: servedPath})
			if tt.repointLater {
				relink(t, filepath.Join(served, "html"), filepath.Dir(served), "current")
			}

			other := exec.CommandContext(t.Context(), "sleep", "60")
			for range links {
				opened, err := tt.open()
				if err != nil {
					t.Fatal(err)
				}
				defer opened.Close()
				other.ExtraFiles = append(other.ExtraFiles, opened)
			}
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				other.Process.Kill()
				other.Wait()
			})

			if err := os.RemoveAll(filepath.Join(served, filepath.FromSlash(tt.replaced))); err != nil {
				t.Fatal(err)
			}
			before := openFiles(t)
			for number := range links {
				// The first files of a process are its input and its two outputs.
				relink(t, fmt.Sprintf("/proc/%d/fd/%d", other.Process.Pid, 3+number), served, tt.replaced)
				wantNotFound(t, addr, tt.target)
			}

			// Connections can take a moment to close.
			after := openFiles(t)
			for waited := time.Now(); after > before+links/4 && time.Since(waited) < 2*time.Second; after = openFiles(t) {
				time.Sleep(20 * time.Millisecond)
			}
			if after > before+links/4 {
				t.Errorf("GET %s with %d links, one after the other, left the server with %d open files after %d before, want no file per link", tt.target, links, after, before)
			}
		})
	}

	t.Run("a link that --path names, re-pointed across separate processes", func(t *testing.T) {
		const procs = 20
		served := newSite(t, map[string]string{"page.txt": "page"})
		parent := filepath.Dir(served)
		link(t, served, parent, "current")
		addr := startSite(t, &Server{Path: filepath.Join(parent, "current")})

		var pids []int
		for range procs {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"page.txt": "other"})
			pid, _ := waiting(t, dir)
			pids = append(pids, pid)
		}

		before := openFiles(t)
		for _, pid := range pids {
			relink(t, fmt.Sprintf("/proc/%d/cwd", pid), parent, "current")
			wantBody(t, addr, "/page.txt", "other")
		}

		after := openFiles(t)
		for waited := time.Now(); after > before+procs/4 && time.Since(waited) < 2*time.Second; after = openFiles(t) {
			time.Sleep(20 * time.Millisecond)
		}
		if after > before+procs/4 {
			t.Errorf("GET /page.txt across %d processes left the server with %d open files after %d before, want no file per process", procs, after, before)
		}
	})

	t.Run("reloads with the custom 404 page re-pointed each time", func(t *testing.T) {
		served := newSite(t, map[string]string{"page.txt": "page"})
		parent := filepath.Dir(served)
		writeFiles(t, parent, map[string]string{"fallback.html": "custom page"})
		page := filepath.Join(parent, "404.html")
		link(t, "fallback.html", parent, "404.html")

		other := exec.CommandContext(t.Context(), "sleep", "60")
		for range links {
			opened, err := openFile()
			if err != nil {
				t.Fatal(err)
			}
			defer opened.Close()
			other.ExtraFiles = append(other.ExtraFiles, opened)
		}
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			other.Process.Kill()
			other.Wait()
		})

		s := &Server{Path: served, CustomNotFoundPage: page, Port: 5000, ETagMaxSize: "5M", LogOutput: io.Discard}
		before := openFiles(t)
		for number := range links {
			relink(t, fmt.Sprintf("/proc/%d/fd/%d", other.Process.Pid, 3+number), parent, "404.html")
			_ = s.Validate()
		}

		after := openFiles(t)
		if after > before+links/4 {
			t.Errorf("Validate() with %d re-pointed custom 404 links left the server with %d open files after %d before, want no file per reload", links, after, before)
		}
	})
}

// When the served folder has a second path by a bind mount and --path goes
// through a link there, re-pointing that link must not grow the server's open files.
func TestLinksInAMountedServedFolderLeaveNothingOpen(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	const links = 40
	openFiles := func(t *testing.T) int {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("the open files of a process can't be listed: %v", err)
		}
		return len(entries)
	}

	served := newSite(t, map[string]string{"page.txt": "page"})
	parent := filepath.Dir(served)
	other := filepath.Join(parent, "mounted")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	mountAt(t, other, "--bind", served)
	link(t, served, served, "html")
	addr := startSite(t, &Server{Path: filepath.Join(other, "html")})

	proc := exec.CommandContext(t.Context(), "sleep", "60")
	for range links {
		gone := filepath.Join(t.TempDir(), "gone")
		if err := os.Mkdir(gone, 0o755); err != nil {
			t.Fatal(err)
		}
		opened, err := os.Open(gone)
		os.Remove(gone)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Close()
		proc.ExtraFiles = append(proc.ExtraFiles, opened)
	}
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		proc.Process.Kill()
		proc.Wait()
	})

	before := openFiles(t)
	for number := range links {
		relink(t, fmt.Sprintf("/proc/%d/fd/%d", proc.Process.Pid, 3+number), served, "html")
		wantNotFound(t, addr, "/page.txt")
	}

	after := openFiles(t)
	for waited := time.Now(); after > before+links/4 && time.Since(waited) < 2*time.Second; after = openFiles(t) {
		time.Sleep(20 * time.Millisecond)
	}
	if after > before+links/4 {
		t.Errorf("GET /page.txt with %d links through a mount left the server with %d open files after %d before, want no file per link", links, after, before)
	}
}

// The answer and the log are the same as where there is a /proc.
func TestMissingPermissionWithoutProcIsAnErrorAndNamedInTheLog(t *testing.T) {
	// Without its bounding set, the root user of that process has to have the
	// permissions that files give.
	if !inAnotherProcess(t, []string{
		"unshare", "--user", "--map-root-user", "--mount",
		"sh", "-c", `mount -t tmpfs none /proc && exec setpriv --bounding-set=-all "$@"`, "sh",
	}, "true") {
		return
	}
	if hasProc() {
		t.Skip("there is a /proc here")
	}

	const inAnswer, inPage = "see application logs", "404 not found"
	tests := []struct {
		name       string
		locked     string
		target     string
		wantStatus int
		want       string
	}{
		{name: "a file", locked: "served/docs/page.txt", target: "/docs/page.txt", wantStatus: http.StatusInternalServerError, want: inAnswer},
		{name: "the folder of a file", locked: "served/docs", target: "/docs/page.txt", wantStatus: http.StatusInternalServerError, want: inAnswer},
		{name: "a listed folder", locked: "served/docs", target: "/docs/", wantStatus: http.StatusInternalServerError, want: inAnswer},
		{name: "a file behind a link", locked: "served/docs/page.txt", target: "/linked.txt", wantStatus: http.StatusNotFound, want: inPage},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served := newSite(t, map[string]string{"docs/page.txt": "page"})
			parent := filepath.Dir(served)
			link(t, "docs/page.txt", served, "linked.txt")
			var logged serverLog
			s := &Server{Path: served, LogOutput: &logged}
			addr := startSite(t, s)

			locked := filepath.Join(parent, filepath.FromSlash(tt.locked))
			if err := os.Chmod(locked, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(locked, 0o755) })
			if f, err := os.Open(locked); err == nil {
				f.Close()
				t.Skip("this user can read a file whatever its mode")
			}

			if got := get(t, addr, tt.target); got.status != tt.wantStatus || !strings.Contains(got.body, tt.want) {
				t.Errorf("GET %s = %d %q, want %d with %q", tt.target, got.status, got.body, tt.wantStatus, tt.want)
			}
			if !strings.Contains(logged.String(), "permission denied") {
				t.Errorf("GET %s logged %q, want it to name the missing permission", tt.target, logged.String())
			}
		})
	}
}

func TestReadLoadedFileRejectsPipeWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "settings.yaml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("unable to create a pipe: %v", err)
	}

	writeFiles(t, dir, map[string]string{"real.yaml": "title: linked\n"})
	link(t, "real.yaml", dir, "linked.yaml")
	data, loaded, err := ReadLoadedFile(filepath.Join(dir, "linked.yaml"))
	if err != nil {
		t.Fatalf("ReadLoadedFile(symlink) returned unexpected error: %v", err)
	}
	t.Cleanup(func() { loaded.file.Close() })
	if string(data) != "title: linked\n" {
		t.Errorf("ReadLoadedFile(symlink) = %q, want %q", data, "title: linked\n")
	}

	done := make(chan error, 1)
	go func() {
		_, f, openErr := ReadLoadedFile(fifo)
		if f != nil && f.file != nil {
			f.file.Close()
		}
		done <- openErr
	}()

	select {
	case err := <-done:
		if !errors.Is(err, errIrregular) {
			t.Errorf("ReadLoadedFile(fifo) error = %v, want errIrregular", err)
		}
	case <-time.After(500 * time.Millisecond):
		fd, openErr := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if openErr == nil {
			syscall.Close(fd)
		}
		<-done
		t.Fatal("ReadLoadedFile(fifo) blocked on a named pipe")
	}
}

func TestOpenPrivatePathSettingsSwapRejectsPipeWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "settings.yaml")
	fifo := filepath.Join(dir, "pipe.yaml")
	writeFiles(t, dir, map[string]string{
		"settings.yaml": "title: settings\n",
		"real.yaml":     "title: linked\n",
	})
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("unable to create a pipe: %v", err)
	}
	link(t, "real.yaml", dir, "linked.yaml")

	linked, err := openPrivatePath(privatePath{location: filepath.Join(dir, "linked.yaml")}, nil)
	if err != nil || linked == nil {
		t.Fatalf("openPrivatePath(symlink) = (%v, %v), want loaded file", linked, err)
	}
	linked.file.Close()

	stopExchange := keepExchanging(t, regular, fifo)
	defer stopExchange()

	finished := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer close(finished)
		for range 500 {
			loaded, openErr := openPrivatePath(privatePath{location: regular}, nil)
			if loaded != nil {
				regularMode := loaded.info.Mode().IsRegular()
				if loaded.file != nil {
					loaded.file.Close()
				}
				if !regularMode {
					errCh <- fmt.Errorf("openPrivatePath returned non-regular mode %v", loaded.info.Mode())
					return
				}
			}
			if openErr != nil && !errors.Is(openErr, errIrregular) && !errors.Is(openErr, errReplaced) && !errors.Is(openErr, os.ErrNotExist) {
				errCh <- fmt.Errorf("openPrivatePath returned unexpected error: %w", openErr)
				return
			}
		}
	}()

	select {
	case <-finished:
		select {
		case runErr := <-errCh:
			t.Fatal(runErr)
		default:
		}
	case <-time.After(1 * time.Second):
		stopExchange()
		for _, candidate := range []string{regular, fifo} {
			if fd, openErr := syscall.Open(candidate, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); openErr == nil {
				syscall.Close(fd)
			}
		}
		<-finished
		t.Fatal("openPrivatePath blocked when settings file was swapped for a named pipe")
	}
}

func TestCustomNotFoundPageInServedProcRoot(t *testing.T) {
	t.Cleanup(keptLinks.Clear)

	container := t.TempDir()
	writeFiles(t, container, map[string]string{
		"page.txt":                "page",
		"404.html":                "container one",
		".http-server.d/404.html": "secret",
	})
	link(t, ".http-server.d", container, "errors")

	otherContainer := t.TempDir()
	writeFiles(t, otherContainer, map[string]string{"404.html": "container two"})

	hostDir := newSite(t, map[string]string{"page.txt": "host"})

	pid1, _ := otherRoot(t, container)
	pid2, _ := otherRoot(t, container)
	pid3, _ := otherRoot(t, otherContainer)

	proc1 := fmt.Sprintf("/proc/%d/root", pid1)
	proc2 := fmt.Sprintf("/proc/%d/root", pid2)
	proc3 := fmt.Sprintf("/proc/%d/root", pid3)

	t.Run("same process root rejects symlink to hidden folder", func(t *testing.T) {
		s := &Server{
			Path:               proc1,
			CustomNotFoundPage: filepath.Join(proc1, "errors", "404.html"),
			ConfigFilePrefix:   ".http-server",
			ETagMaxSize:        "5M",
			LogOutput:          io.Discard,
		}
		page, err := s.loadNotFoundPage()
		if !errors.Is(err, errPrivate) {
			t.Fatalf("loadNotFoundPage() = (%v, %v), want errPrivate", page, err)
		}
	})

	t.Run("second process sharing served root rejects symlink to hidden folder", func(t *testing.T) {
		s := &Server{
			Path:               proc1,
			CustomNotFoundPage: filepath.Join(proc2, "errors", "404.html"),
			ConfigFilePrefix:   ".http-server",
			ETagMaxSize:        "5M",
			LogOutput:          io.Discard,
		}
		page, err := s.loadNotFoundPage()
		if !errors.Is(err, errPrivate) {
			t.Fatalf("loadNotFoundPage() = (%v, %v), want errPrivate", page, err)
		}
	})

	t.Run("page borrows served pin instead of rereading keptLinks", func(t *testing.T) {
		pagePath := filepath.Join(proc1, "404.html")
		_, _, release, err := evalSetting(proc3, true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		otherSnap := keptLinks.borrow(proc3)
		if otherSnap == nil || otherSnap.links[proc3] == nil {
			t.Fatalf("expected pinned link for %q", proc3)
		}
		defer otherSnap.release()
		keptLinks.slot(pagePath).replace(nil, map[string]*pinnedLink{proc1: otherSnap.links[proc3]})
		t.Cleanup(keptLinks.Clear)

		s := &Server{
			Path:               proc1,
			CustomNotFoundPage: pagePath,
			ETagMaxSize:        "5M",
			LogOutput:          io.Discard,
		}
		got, err := s.loadNotFoundPage()
		if err != nil {
			t.Fatalf("loadNotFoundPage() returned unexpected error: %v", err)
		}
		if string(got.body) != "container one" {
			t.Errorf("loadNotFoundPage() body = %q, want %q", got.body, "container one")
		}
	})

	t.Run("alternate process root page is not persisted in keptLinks", func(t *testing.T) {
		pagePath := filepath.Join(proc3, "404.html")
		s := &Server{
			Path:               hostDir,
			CustomNotFoundPage: pagePath,
			ETagMaxSize:        "5M",
			LogOutput:          io.Discard,
		}
		got, err := s.loadNotFoundPage()
		if err != nil {
			t.Fatalf("loadNotFoundPage() returned unexpected error: %v", err)
		}
		if string(got.body) != "container two" {
			t.Errorf("loadNotFoundPage() body = %q, want %q", got.body, "container two")
		}
		if snap := keptLinks.borrow(pagePath); snap != nil {
			snap.release()
			t.Errorf("keptLinks retained pin for custom 404 page %q", pagePath)
		}
	})
}

func TestWalkBoundaryDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"file.txt": "not a directory"})

	tests := []struct {
		name             string
		segments         []string
		replacedOnNotDir bool
		wantErr          error
	}{
		{
			name:             "non-directory intermediate segment returns errReplaced when replacedOnNotDir is false",
			segments:         []string{"file.txt", "child"},
			replacedOnNotDir: false,
			wantErr:          errReplaced,
		},
		{
			name:             "non-directory leaf segment returns ENOTDIR when replacedOnNotDir is false",
			segments:         []string{"file.txt"},
			replacedOnNotDir: false,
			wantErr:          syscall.ENOTDIR,
		},
		{
			name:             "non-directory leaf segment returns errReplaced when replacedOnNotDir is true",
			segments:         []string{"file.txt"},
			replacedOnNotDir: true,
			wantErr:          errReplaced,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := walkBoundaryDir(dir, tt.segments, tt.replacedOnNotDir)
			if got != nil {
				got.Close()
				t.Errorf("walkBoundaryDir(%q, %v, %t) returned non-nil file", dir, tt.segments, tt.replacedOnNotDir)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("walkBoundaryDir(%q, %v, %t) error = %v, want %v", dir, tt.segments, tt.replacedOnNotDir, err, tt.wantErr)
			}
		})
	}
}
