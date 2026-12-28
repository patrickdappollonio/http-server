package server

import (
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
// and passes every answer to check. A request without an answer fails the test.
func visitFor(t *testing.T, duration time.Duration, addr, target string, check func(status int, body string)) {
	t.Helper()

	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 8},
	}
	defer client.CloseIdleConnections()

	deadline := time.Now().Add(duration)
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
				check(resp.StatusCode, string(body))
			}
		})
	}
	visitors.Wait()
}

// Someone who can write to the served folder keeps exchanging something in it
// with a link to a hidden file or folder. A request that arrives in between
// gets the public file or an error.
func TestExchangingAFolderForALinkServesNothingHidden(t *testing.T) {
	const hidden = "hidden content"

	tests := []struct {
		name      string
		target    string
		exchanged string
		linkTo    string
		want      string
	}{
		{name: "a folder", target: "/d/page.txt", exchanged: "d", linkTo: ".http-server.d", want: "public"},
		{name: "a folder further up", target: "/up/in/deep/page.txt", exchanged: "up/in", linkTo: "../.http-server.d", want: "public"},
		{name: "a listed folder", target: "/d/?output=plain-list", exchanged: "d", linkTo: ".http-server.d", want: "page.txt\n"},
		{name: "a file", target: "/d/page.txt", exchanged: "d/page.txt", linkTo: ".http-server.txt", want: "public"},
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
			link(t, tt.linkTo, served, tt.exchanged+".link")
			addr := startSite(t, &Server{Path: served, ConfigFilePrefix: ".http-server"})
			keepExchanging(t, filepath.Join(served, tt.exchanged), filepath.Join(served, tt.exchanged+".link"))

			visitFor(t, 2*time.Second, addr, tt.target, func(status int, body string) {
				if strings.Contains(body, hidden) || status == http.StatusOK && body != tt.want {
					t.Errorf("GET %s = %d %q, want %q or an error", tt.target, status, body, tt.want)
				}
			})
		})
	}
}
