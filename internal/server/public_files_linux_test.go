package server

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		{name: "the custom 404 page", target: "/missing", exchanged: "404.html", want: "custom page"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			writeFiles(t, parent, map[string]string{"site/d/page.txt": "public", "404.html": "custom page"})
			addr := startSite(t, &Server{Path: filepath.Join(parent, "site"), CustomNotFoundPage: filepath.Join(parent, "404.html")})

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

// Someone who can write to the served folder keeps exchanging a folder on the
// way to the custom 404 page, or the link to the version in use changes all the
// time while the page of one version is a link to a private file.
func TestExchangesOnTheWayToTheCustomNotFoundPageShowNothingPrivate(t *testing.T) {
	const private = "private content"

	tests := []struct {
		name      string
		path      string
		page      string
		exchanged [2]string
	}{
		{name: "a folder of the served folder", path: "current", page: "current/errors/404.html", exchanged: [2]string{"v1/errors", "v1/private"}},
		{name: "a folder of the served folder for a hidden one", path: "current", page: "current/errors/404.html", exchanged: [2]string{"v1/errors", "v1/hidden"}},
		{name: "the version in use", path: "current", page: "current/404.html", exchanged: [2]string{"current", "next"}},
		{name: "the version in use, further on than --path", path: "site", page: "current/404.html", exchanged: [2]string{"current", "next"}},
		{name: "the version in use, further on than the page", path: "current", page: "pages/404.html", exchanged: [2]string{"current", "next"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			at := func(name string) string { return filepath.Join(parent, filepath.FromSlash(name)) }
			writeFiles(t, parent, map[string]string{
				"v1/errors/404.html":         "custom page",
				"v1/404.html":                "custom page",
				"v1/.http-server.d/404.html": private,
				"v2/page.txt":                "page",
				"vault/404.html":             private,
			})
			link(t, "../vault", parent, "v1/private")
			link(t, ".http-server.d", parent, "v1/hidden")
			link(t, "../vault/404.html", parent, "v2/404.html")
			link(t, "v1", parent, "current")
			link(t, "v2", parent, "next")
			link(t, "current", parent, "site")
			link(t, "current", parent, "pages")

			addr := startSite(t, &Server{Path: at(tt.path), CustomNotFoundPage: at(tt.page), ConfigFilePrefix: ".http-server"})
			keepExchanging(t, at(tt.exchanged[0]), at(tt.exchanged[1]))

			visitFor(t, 2*time.Second, addr, "/missing", func(status int, body string) bool {
				if body != "custom page" && body != "404 not found" {
					t.Errorf("GET /missing = %d %q, want the custom page or the plain 404", status, body)
				}
				return body == "custom page"
			})
		})
	}
}

// A file server for Windows clients takes such a lease on a file a client has
// open. The system asks it to give the lease up when another program opens the
// file, and answers that program that the file is busy unless it wants to wait.
func TestFileUnderAWriteLeaseIsSentOnceTheLeaseIsGivenUp(t *testing.T) {
	tests := []struct {
		name       string
		leased     string
		target     string
		wantStatus int
		want       string
	}{
		{name: "a file", leased: "served/page.txt", target: "/page.txt", wantStatus: http.StatusOK, want: "page"},
		{name: "the custom 404 page", leased: "404.html", target: "/missing", wantStatus: http.StatusNotFound, want: "custom page"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served := newSite(t, map[string]string{"page.txt": "page"})
			parent := filepath.Dir(served)
			writeFiles(t, parent, map[string]string{"404.html": "custom page"})
			addr := startSite(t, &Server{Path: served, CustomNotFoundPage: filepath.Join(parent, "404.html")})

			holder, err := os.OpenFile(filepath.Join(parent, filepath.FromSlash(tt.leased)), os.O_RDWR, 0)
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

			if got := get(t, addr, tt.target); got.status != tt.wantStatus || got.body != tt.want {
				t.Errorf("GET %s = %d %q, want %d %q", tt.target, got.status, got.body, tt.wantStatus, tt.want)
			}
		})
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

	t.Run("the custom 404 page", func(t *testing.T) {
		page := filepath.Join(filepath.Dir(served), "404.html")
		writeFiles(t, container, map[string]string{page: "their page"})
		addr := startSite(t, &Server{Path: served, CustomNotFoundPage: root + page})

		if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "their page" {
			t.Errorf("GET /missing = %d %q, want 404 with the page of that container", got.status, got.body)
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

// The link to the root of this process reads "/" too, and leads nowhere else:
// a full-path link in the served folder still leads into it.
func TestFolderGivenThroughTheRootOfThisProcessKeepsItsLinks(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	link(t, filepath.Join(served, "page.txt"), served, "absolute.txt")
	addr := startSite(t, &Server{Path: "/proc/self/root" + served})

	wantBody(t, addr, "/page.txt", "page")
	wantBody(t, addr, "/absolute.txt", "page")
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

// The system gives the number of a process that ended to a new one, here a
// process that has the root folder of the server: the path of the served
// folder and of the page then leads to the server's own folder of that name.
func TestFolderOfAProcessThatEndedIsNotTakenFromOneWithItsNumber(t *testing.T) {
	// Processes that are numbered on their own get a number again soon.
	if !inOwnMounts(t, "--pid", "--fork", "--mount-proc") {
		return
	}

	served := newSite(t, map[string]string{"page.txt": "this container", "404.html": "our page"})
	container := t.TempDir()
	writeFiles(t, filepath.Join(container, served), map[string]string{"page.txt": "that container", "404.html": "their page"})
	pid, stop := otherRoot(t, container)
	theirs := fmt.Sprintf("/proc/%d/root%s", pid, served)
	addr := startSite(t, &Server{Path: theirs, CustomNotFoundPage: filepath.Join(theirs, "404.html")})

	wantBody(t, addr, "/page.txt", "that container")
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "their page" {
		t.Fatalf("GET /missing = %d %q, want 404 with the page of that container", got.status, got.body)
	}

	wantGone := func(when string) {
		t.Helper()
		if got := get(t, addr, "/page.txt"); got.status == http.StatusOK || strings.Contains(got.body, "this container") {
			t.Errorf("GET /page.txt %s = %d %q, want a 404 or an error", when, got.status, got.body)
		}
		if got := get(t, addr, "/missing"); got.status < http.StatusBadRequest || strings.Contains(got.body, "page") {
			t.Errorf("GET /missing %s = %d %q, want the plain 404 or an error", when, got.status, got.body)
		}
	}
	stop()
	wantGone("after that container ended")

	for range 50 {
		if err := os.WriteFile("/proc/sys/kernel/ns_last_pid", []byte(strconv.Itoa(pid-1)), 0o644); err != nil {
			t.Skipf("the number of the next process can't be chosen here: %v", err)
		}
		next := exec.CommandContext(t.Context(), "sleep", "60")
		if err := next.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			next.Process.Kill()
			next.Wait()
		})
		if next.Process.Pid == pid {
			wantGone("after another process got its number")
			return
		}
	}
	t.Skipf("no new process got the number %d", pid)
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

	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "404 not found" {
		t.Errorf("GET /missing = %d %q, want the plain 404", got.status, got.body)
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

	const marker = "HTTP_SERVER_TEST_IN_OWN_MOUNTS"
	if os.Getenv(marker) != "" {
		return true
	}

	unshare := append([]string{"unshare", "--user", "--map-root-user", "--mount"}, more...)
	if out, err := exec.CommandContext(t.Context(), unshare[0], append(unshare[1:], "mount", "-t", "tmpfs", "none", t.TempDir())...).CombinedOutput(); err != nil {
		t.Skipf("no process can mount folders here: %v: %s", err, out)
	}

	cmd := exec.CommandContext(t.Context(), unshare[0], append(unshare[1:], os.Args[0], "-test.run", "^"+t.Name()+"$", "-test.count=1")...)
	cmd.Env = append(os.Environ(), marker+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("in a process with mounts of its own: %v\n%s", err, out)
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

// A folder of the served folder is mounted outside it too, as Kubernetes does
// with a part of a volume, and the page is given by that path: no link and no
// folder on the way to it shows that visitors' files hold the page. Linux
// lists the space in the name of the folder in another form.
func TestCustomNotFoundPageThroughAMountOfAFolderInTheServedFolderStaysPublic(t *testing.T) {
	if !inOwnMounts(t) {
		return
	}

	const private = "private content"
	newFiles := func(t *testing.T, volume bool) (string, *Server) {
		parent := t.TempDir()
		for _, folder := range []string{"site/error pages", "error pages"} {
			if err := os.MkdirAll(filepath.Join(parent, filepath.FromSlash(folder)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if volume {
			mountAt(t, filepath.Join(parent, "site", "error pages"), "-t", "tmpfs", "none")
		}
		writeFiles(t, parent, map[string]string{
			"site/page.txt":                  "page",
			"site/error pages/404.html":      "custom page",
			"site/error pages/deep/404.html": "custom page",
			"vault/404.html":                 private,
			"private.html":                   private,
		})
		mountAt(t, filepath.Join(parent, "error pages"), "--bind", filepath.Join(parent, "site", "error pages"))
		return parent, &Server{Path: filepath.Join(parent, "site")}
	}

	for name, volume := range map[string]bool{"a folder": false, "a volume mounted in the served folder": true} {
		t.Run(name+", with the page replaced by a link", func(t *testing.T) {
			parent, s := newFiles(t, volume)
			s.CustomNotFoundPage = filepath.Join(parent, "error pages", "404.html")
			addr := startSite(t, s)
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Fatalf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
			}

			if err := os.Remove(filepath.Join(parent, "site", "error pages", "404.html")); err != nil {
				t.Fatal(err)
			}
			link(t, filepath.Join(parent, "private.html"), parent, "site/error pages/404.html")

			for _, target := range []string{"/missing", "/error%20pages/404.html"} {
				if got := get(t, addr, target); got.status != http.StatusNotFound || got.body != "404 not found" {
					t.Errorf("GET %s = %d %q, want the plain 404", target, got.status, got.body)
				}
			}
			if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "outside the served folder") {
				t.Errorf("Validate() = %v, want an error that a link leads outside the served folder", err)
			}
		})

		t.Run(name+", with a folder on the way exchanged for a link", func(t *testing.T) {
			parent, s := newFiles(t, volume)
			s.CustomNotFoundPage = filepath.Join(parent, "error pages", "deep", "404.html")
			addr := startSite(t, s)
			link(t, filepath.Join(parent, "vault"), parent, "site/error pages/link")
			keepExchanging(t, filepath.Join(parent, "site", "error pages", "deep"), filepath.Join(parent, "site", "error pages", "link"))

			visitFor(t, 2*time.Second, addr, "/missing", func(status int, body string) bool {
				if body != "custom page" && body != "404 not found" {
					t.Errorf("GET /missing = %d %q, want the custom page or the plain 404", status, body)
				}
				return body == "custom page"
			})
		})
	}
}
