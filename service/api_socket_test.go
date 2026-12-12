package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mame82/P4wnP1_aloa/service/auth"
)

// A short directory: a unix socket path may be at most 108 bytes on Linux,
// and t.TempDir() can be longer than that under some runners.
func socketTestDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "p4sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()
}

// An HTTP client that reaches the socket and nothing else.
func socketClient(path string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
		},
	}
}

// The two modes are the whole promise to a caller: a directory nobody but the
// owner can write, and a socket anyone may connect to.
func TestAPISocketDirectoryAndSocketModes(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "engine", "api.sock")
	// A umask that would leave both wrong if the code relied on it.
	old := syscall.Umask(0077)
	lis, err := listenAPISocket(path)
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, filepath.Dir(path)); !m.IsDir() || m.Perm() != 0755 {
		t.Errorf("directory mode = %v, want drwxr-xr-x", m)
	}
	if m := modeOf(t, path); m&os.ModeSocket == 0 || m.Perm() != 0666 {
		t.Errorf("socket mode = %v, want a socket with rw-rw-rw-", m)
	}
	lis.Close()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("the socket is still there after Close (err = %v)", err)
	}
}

// A directory left group- or world-writable by an earlier run, or by a
// mistake, is tightened rather than trusted.
func TestAPISocketTightensALooseDirectory(t *testing.T) {
	dir := filepath.Join(socketTestDir(t), "engine")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	lis, err := listenAPISocket(filepath.Join(dir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	if m := modeOf(t, dir); m.Perm() != 0755 {
		t.Errorf("directory mode = %v after listening, want rwxr-xr-x", m.Perm())
	}
}

// A service that was killed leaves its socket behind. The next start must
// replace it, or one SIGKILL would cost the panel its engine until a reboot.
func TestAPISocketReplacesAStaleSocket(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "engine", "api.sock")
	if err := os.Mkdir(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	if modeOf(t, path)&os.ModeSocket == 0 {
		t.Fatal("the test did not leave a stale socket behind")
	}

	lis, err := listenAPISocket(path)
	if err != nil {
		t.Fatalf("a stale socket was not replaced: %v", err)
	}
	defer lis.Close()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("the replaced socket does not accept: %v", err)
	}
	c.Close()
}

// Anything at the path that is not a socket is refused and left exactly as it
// was: never followed, never removed.
func TestAPISocketRefusesWhatIsNotASocket(t *testing.T) {
	t.Run("a regular file", func(t *testing.T) {
		path := filepath.Join(socketTestDir(t), "engine", "api.sock")
		os.Mkdir(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte("keep me"), 0600); err != nil {
			t.Fatal(err)
		}
		if lis, err := listenAPISocket(path); err == nil {
			lis.Close()
			t.Fatal("listened over a regular file")
		}
		if b, _ := os.ReadFile(path); string(b) != "keep me" {
			t.Errorf("the file was changed: %q", b)
		}
	})

	t.Run("a link to a file elsewhere", func(t *testing.T) {
		base := socketTestDir(t)
		path := filepath.Join(base, "engine", "api.sock")
		os.Mkdir(filepath.Dir(path), 0755)
		victim := filepath.Join(base, "victim")
		if err := os.WriteFile(victim, []byte("keep me"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, path); err != nil {
			t.Fatal(err)
		}
		if lis, err := listenAPISocket(path); err == nil {
			lis.Close()
			t.Fatal("listened through a link")
		}
		if b, _ := os.ReadFile(victim); string(b) != "keep me" {
			t.Errorf("the link's target was changed: %q", b)
		}
		if modeOf(t, path)&os.ModeSymlink == 0 {
			t.Error("the link itself was removed or replaced")
		}
	})

	t.Run("a dangling link", func(t *testing.T) {
		base := socketTestDir(t)
		path := filepath.Join(base, "engine", "api.sock")
		os.Mkdir(filepath.Dir(path), 0755)
		target := filepath.Join(base, "made-by-the-service")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if lis, err := listenAPISocket(path); err == nil {
			lis.Close()
			t.Fatal("listened through a dangling link")
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Error("the service created the dangling link's target")
		}
	})

	t.Run("the directory is a link", func(t *testing.T) {
		base := socketTestDir(t)
		elsewhere := filepath.Join(base, "elsewhere")
		os.Mkdir(elsewhere, 0755)
		if err := os.Symlink(elsewhere, filepath.Join(base, "engine")); err != nil {
			t.Fatal(err)
		}
		if lis, err := listenAPISocket(filepath.Join(base, "engine", "api.sock")); err == nil {
			lis.Close()
			t.Fatal("listened inside a directory that is a link")
		}
		if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
			t.Errorf("something was created behind the link: %v", entries)
		}
	})

	t.Run("a relative path", func(t *testing.T) {
		if lis, err := listenAPISocket("engine/api.sock"); err == nil {
			lis.Close()
			t.Fatal("listened on a relative path")
		}
	})
}

// The socket carries the JSON API and nothing else, and the JSON API still
// asks every caller for a token.
func TestAPISocketServesOnlyTheAPIAndStillAuthenticates(t *testing.T) {
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := auth.NewManager(store, auth.NewSessions(), time.Hour)
	t.Cleanup(mgr.Close)
	tokPath := filepath.Join(t.TempDir(), "p4", "panel.token")
	if err := mgr.ProvisionPanelToken(tokPath); err != nil {
		t.Fatal(err)
	}
	panelTok, _ := os.ReadFile(tokPath)

	// The real authenticate(), in front of a handler that says what it saw.
	// (The full bridge needs a running service; what is under test here is
	// the path a request takes to reach authenticate() at all.)
	a := &apiHandler{authMgr: mgr}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.authenticate(w, r); !ok {
			return
		}
		apiJSON(w, http.StatusOK, map[string]string{"reached": r.URL.Path})
	})
	api := http.StripPrefix(strings.TrimSuffix(APIPrefix, "/"), mux)

	path := filepath.Join(socketTestDir(t), "engine", "api.sock")
	stop, err := startAPISocket(path, api)
	if err != nil {
		t.Fatal(err)
	}
	client := socketClient(path)

	get := func(method, p, token string) (int, string) {
		t.Helper()
		// "localhost" is what a client puts in Host when it is given a socket.
		req, _ := http.NewRequest(method, "http://localhost"+p, strings.NewReader("null"))
		if token != "" {
			req.Header.Set(auth.HTTPAuthHeader, "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, p, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if c, _ := get("POST", "/api/v1/rpc/GetWiFiState", ""); c != http.StatusUnauthorized {
		t.Errorf("no token over the socket = %d, want 401: the socket must not be a way round authentication", c)
	}
	if c, _ := get("POST", "/api/v1/rpc/GetWiFiState", "not-a-token"); c != http.StatusUnauthorized {
		t.Errorf("a wrong token over the socket = %d, want 401", c)
	}
	if c, body := get("POST", "/api/v1/rpc/GetWiFiState", string(panelTok)); c != http.StatusOK || !strings.Contains(body, "/rpc/GetWiFiState") {
		t.Errorf("the panel's token over the socket = %d %q, want 200", c, body)
	}
	if c, _ := get("POST", "/api/v1/rpc/FSWriteFile", string(panelTok)); c != http.StatusForbidden {
		t.Errorf("the panel's token on FSWriteFile over the socket = %d, want 403: the allowlist must hold here too", c)
	}
	stop()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("the socket is still there after stop (err = %v)", err)
	}
	if _, err := net.DialTimeout("unix", path, time.Second); err == nil {
		t.Error("the socket still accepts after stop")
	}
}

// Only /api/v1/ is passed on. The handler given here answers 200 to anything
// at all, so a 404 can only come from the socket's own filter: with the real
// API behind it the prefix strip would refuse these too, and the test could
// not tell whether the filter was there.
func TestAPISocketPassesOnNothingOutsideTheAPI(t *testing.T) {
	var reached []string
	anything := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
	path := filepath.Join(socketTestDir(t), "engine", "api.sock")
	stop, err := startAPISocket(path, anything)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := socketClient(path)
	status := func(p string) int {
		t.Helper()
		resp, err := client.Post("http://localhost"+p, "application/json", strings.NewReader("null"))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if c := status("/api/v1/rpc/GetWiFiState"); c != http.StatusOK {
		t.Fatalf("the API itself = %d over the socket, want 200", c)
	}
	for _, p := range []string{"/", "/app/", "/app/index.html", "/api/auth/login", "/api/auth/health",
		"/api/v2/rpc", "/api/v1", "/API/V1/rpc"} {
		if c := status(p); c != http.StatusNotFound {
			t.Errorf("%s over the socket = %d, want 404: only the JSON API is served here", p, c)
		}
	}
	if len(reached) != 1 {
		t.Errorf("the handler behind the socket saw %v; it should have seen the one API call", reached)
	}
}

// A failure is reported, not fatal, and a missing API is one.
func TestAPISocketFailureIsAnErrorNotAPanic(t *testing.T) {
	if stop, err := startAPISocket(filepath.Join(socketTestDir(t), "engine", "api.sock"), nil); err == nil {
		stop()
		t.Error("started with no API to serve")
	}
	// The directory's place is taken by a file: the service must say so and
	// carry on, as it does when the token cannot be written.
	base := socketTestDir(t)
	if err := os.WriteFile(filepath.Join(base, "engine"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	if stop, err := startAPISocket(filepath.Join(base, "engine", "api.sock"), ok); err == nil {
		stop()
		t.Error("started although the directory could not be made")
	}
}
