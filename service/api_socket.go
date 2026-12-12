package service

// api_socket.go -- the JSON API on a unix socket, for callers on this device.
//
// # WHY A SECOND LISTENER
//
// The CardputerZero panel and the hotspot helper both run on this box and both
// called the API at 127.0.0.1:8000. Port 8000 is unprivileged: whenever this
// service is down (an upgrade, a crash, a stop) any local process can bind it
// and answer in the engine's place. Such a process cannot use the token it is
// handed -- sessions live in this process and die with it -- but it can LIE:
// show the operator a join QR for a network of its choosing, or, worse, hand
// the root hotspot helper an SSID and a key that then go into hostapd.conf.
// Nothing on the caller's side could tell the difference, because a TCP port
// says nothing about who is behind it.
//
// A unix socket in a directory only root can write does. Nobody but root can
// create, replace or remove a name in /run/p4wnp1-engine, so a caller that
// finds a socket there, owned by root, in a directory owned by root and
// writable by nobody else, is talking to something root started. It can check
// that with lstat before it connects, and ask the kernel for the peer's uid
// (SO_PEERCRED) after -- two things that do not exist for a TCP port.
//
// # WHAT IS SERVED HERE
//
// The JSON API under /api/v1/ and nothing else: not the console's files, not
// the login endpoint, not gRPC-web. The handler is the SAME one the TCP
// listener mounts, so every request still authenticates with a bearer token,
// the panel's credential is still held to its allowlist (auth/panelcred.go),
// and tools/check-api-auth.sh still covers every route. The socket adds a way
// for a caller to know the server; it removes nothing the server asks of the
// caller.
//
// # WHO MAY CONNECT
//
// Anyone on the box (mode 0666). That is no wider than the TCP listener, which
// is on 0.0.0.0, and the token is the access control in both places. Narrowing
// it to a group would make this service depend on a group name that only some
// images have.
//
// # WHY THE SERVICE MAKES THE DIRECTORY ITSELF
//
// P4wnP1.service starts before sysinit.target with no default dependencies, so
// systemd-tmpfiles may not have run when this does. The token directory is made
// the same way for the same reason.
//
// Port 8000 is untouched: the console and old panels keep working there.

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/netutil"
)

// apiSocketPath is where the JSON API listens for callers on this device. A
// variable so tests can point it at a temporary directory. The panel package's
// build looks for this exact string in the binary before it tells the panel
// "this engine has the socket", so do not assemble it from parts.
var apiSocketPath = "/run/p4wnp1-engine/api.sock"

// maxAPISocketConns caps simultaneous connections on the socket. The panel
// opens one per call and the hotspot helper one per bring-up.
const maxAPISocketConns = 32

// listenAPISocket makes the socket's directory and listens on path.
//
// The directory ends up 0755 and owned by this process; the socket 0666. An
// old socket left by a killed service is replaced. Anything else found at the
// path -- a file, a link, a directory -- is an error and is left exactly as it
// was: this never follows a link and never removes what it did not make.
func listenAPISocket(path string) (net.Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("API socket path %q is not absolute", path)
	}
	dir := filepath.Dir(path)

	// Mkdir, not MkdirAll: the parent (/run) is there or nothing is.
	if err := os.Mkdir(dir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create API socket directory: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("check API socket directory: %w", err)
	}
	if !fi.IsDir() { // Lstat: a link to a directory is not a directory
		return nil, fmt.Errorf("API socket directory %s is not a directory", dir)
	}
	// Ours, or it is not used: a directory somebody else owns is one they can
	// rename the socket out of.
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("API socket directory %s belongs to uid %d, not to this service", dir, st.Uid)
	}
	// Exactly 0755 whatever the umask was, and whatever an earlier run left.
	if err := os.Chmod(dir, 0755); err != nil {
		return nil, fmt.Errorf("set API socket directory mode: %w", err)
	}

	if old, err := os.Lstat(path); err == nil {
		if old.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket; leaving it alone", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove the old API socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("check API socket path: %w", err)
	}

	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on API socket: %w", err)
	}
	// Between the bind and this chmod the socket has whatever the umask left,
	// which is never MORE than 0666 minus the umask: the gap can only refuse a
	// caller, not admit one.
	if err := os.Chmod(path, 0666); err != nil {
		lis.Close()
		return nil, fmt.Errorf("set API socket mode: %w", err)
	}
	return netutil.LimitListener(lis, maxAPISocketConns), nil
}

// apiSocketHandler is what the socket serves: the JSON API and nothing else.
func apiSocketHandler(api http.Handler) http.Handler {
	only := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, APIPrefix) {
			api.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
	// The same two wrappers as the TCP server, for the same reasons: a panic
	// in an RPC must not end the process, and a peer that sends nothing must
	// not hold a connection for ever.
	return withRequestReadDeadline(RecoverHandler(only))
}

// startAPISocket serves api on the unix socket at path and returns a function
// that stops it and removes the socket. The caller decides what a failure
// means; for the service it is a warning, not a reason to stay down.
func startAPISocket(path string, api http.Handler) (stop func(), err error) {
	if api == nil {
		return nil, errors.New("the JSON API is unavailable, so there is nothing to serve on the socket")
	}
	lis, err := listenAPISocket(path)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           apiSocketHandler(api),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Never fatal. Port 8000 is still there, and a device that will
			// not boot is worse than one whose panel says "No service".
			fmt.Fprintf(os.Stderr, "WARNING: the API socket stopped serving: %v\n", err)
		}
	}()
	return func() {
		// Close closes the listener, and closing a unix listener unlinks it.
		_ = srv.Close()
	}, nil
}
