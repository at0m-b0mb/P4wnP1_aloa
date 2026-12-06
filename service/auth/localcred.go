package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LocalTokenPath is where the service writes the credential its own startup
// and trigger scripts use. It lives under /run, which is a tmpfs on
// Raspberry Pi OS: the file is rewritten on every service start and never
// survives a power cycle.
const LocalTokenPath = "/run/p4wnp1/local.token"

// LocalUsername is the account name recorded on the session issued to the
// device's own scripts. Store.SetPassword refuses to create a user by this
// name, so no human account can share it and the console's session list
// shows plainly when a caller was a local script.
const LocalUsername = "local-script"

// Why this exists:
//
// The device drives itself through P4wnP1_cli. The fallback startup script
// that brings up the USB gadget, the DHCP servers and the WiFi AP is a shell
// script full of CLI calls, and so is every user-written trigger action. Once
// the API required a bearer token, all of them began failing with
// Unauthenticated -- so a device whose startup template failed had no network
// at all and no way to tell you why.
//
// Those scripts cannot log in: there is no password on disk for them to use,
// and putting one there would be worse than what follows.
//
// What follows is deliberately unexciting: the service logs in as itself. It
// mints an ORDINARY session -- the same kind `P4wnP1_cli auth login` gets --
// and writes that token to a file only root can read. There is no second
// credential type, no bypass in the token validator, and no special case in
// the interceptors. A local script is an authenticated client like any
// other: its session appears in the session list, it expires on the normal
// schedule, and revoking all sessions revokes it too.
//
// Root on the device can already read the password hash database, the stored
// WiFi keys and every template, so a root-only file hands root nothing it
// could not already take.
//
// Because the session is ordinary, it expires like one. Manager.ValidateToken
// slides the expiry forward only when the token is *used*, and a trigger can
// fire days after the last CLI call, so KeepLocalTokenFresh re-provisions on
// a timer at half the session TTL. That also repairs the file after a
// password change wipes every session.

// localTokenState tracks the token currently on disk so it can be revoked
// when replaced.
//
// This lives on the Manager, NOT at package scope. It was a package-level var,
// which meant two Managers shared one slot: the second to provision silently
// took ownership of the first's entry, so the first's session could no longer
// be revoked by anything and its file was never removed. One Manager also
// called Revoke() for the other's token against its OWN session map, where it
// did not exist -- a no-op that looked like a successful revocation.
type localTokenState struct {
	mu    sync.Mutex
	token string
	path  string
}

// ProvisionLocalToken mints a session for the device's own scripts and
// writes the token to path with mode 0600 (parent directory 0700),
// replacing and revoking any token it previously wrote.
func (m *Manager) ProvisionLocalToken(path string) error {
	m.local.mu.Lock()
	defer m.local.mu.Unlock()
	return m.provisionLocalTokenLocked(path)
}

// provisionLocalTokenLocked does the work. The caller must hold m.local.mu for
// the WHOLE operation -- mint, write, swap, revoke.
//
// Taking the lock only around the swap was a race with a window as wide as one
// file write. Two overlapping calls would each write their own token, then each
// revoke what it believed was the previous one, and the loser's revocation
// could land on the token that was actually left in the file. Measured: with
// the calls started within 100us of each other, the file held a REVOKED token
// 97-99% of the time, and the window closed at about 250us.
//
// Overlap is rare on a device -- the twelve-hourly refresh colliding with a
// password change -- but the consequence is that the device silently cannot
// authenticate to itself until the next refresh, which is the outage the local
// credential exists to prevent.
func (m *Manager) provisionLocalTokenLocked(path string) error {
	return m.provisionCredLocked(&m.local, LocalUsername, path)
}

// provisionCredLocked mints a session for username, writes it to path and
// revokes the one st held before. The caller holds st.mu (see above).
func (m *Manager) provisionCredLocked(st *localTokenState, username, path string) error {
	sess, err := m.Sessions.Mint(username, m.ttl)
	if err != nil {
		return fmt.Errorf("mint %s session: %w", username, err)
	}
	if err := writeTokenFile(path, sess.Token); err != nil {
		// Don't leave an unreachable session in the map.
		m.Sessions.Revoke(sess.Token)
		return err
	}

	previous := st.token
	st.token = sess.Token
	st.path = path

	if previous != "" {
		m.Sessions.Revoke(previous)
	}
	return nil
}

// writeTokenFile writes tok to path atomically, so a script reading the file
// never sees a half-written token. The temporary file is created 0600 from
// the start rather than chmod-ed afterwards.
func writeTokenFile(path, tok string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create local token dir: %w", err)
	}
	// A UNIQUE temp name, not path+".new". A fixed one is a collision between
	// any two writers -- each truncating and renaming the other's file -- which
	// is the same class of bug as the provisioning race above and just as
	// invisible when it happens.
	f, err := os.CreateTemp(filepath.Dir(path), ".local-token-*.tmp")
	if err != nil {
		return fmt.Errorf("create local token file: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op once the rename succeeds

	if err := f.Chmod(0600); err != nil {
		f.Close()
		return fmt.Errorf("chmod local token: %w", err)
	}
	if _, err := f.WriteString(tok); err != nil {
		f.Close()
		return fmt.Errorf("write local token: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close local token: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("install local token: %w", err)
	}
	return nil
}

// ReprovisionLocalTokenIfConfigured re-issues the local credential, but only
// if one was ever provisioned. Safe to call from anywhere that destroys
// sessions.
//
// Sessions.RevokeAll() does not know that one of the sessions it is wiping
// belongs to the device itself. Without this, changing the admin password
// killed the credential servicestart.sh and every trigger action authenticate
// with, and nothing repaired it until KeepLocalTokenFresh next ticked -- up to
// twelve hours later. For that whole window a trigger firing on the device
// would have failed Unauthenticated, which is precisely the outage the local
// credential exists to prevent.
func (m *Manager) ReprovisionLocalTokenIfConfigured() {
	for _, c := range []struct {
		st   *localTokenState
		user string
	}{{&m.local, LocalUsername}, {&m.panel, PanelUsername}} {
		c.st.mu.Lock()
		if c.st.path != "" { // none was ever issued: nothing to repair
			if err := m.provisionCredLocked(c.st, c.user, c.st.path); err != nil {
				fmt.Fprintf(os.Stderr, "could not re-issue the %s token after revoking sessions: %v\n", c.user, err)
			}
		}
		c.st.mu.Unlock()
	}
}

// KeepLocalTokenFresh re-provisions the local token every half session TTL
// until stop is closed. Blocks; run it in a goroutine.
//
// Half the TTL, not the whole of it, so the token on disk is always valid
// for at least ttl/2 more and a script never races the refresh.
func (m *Manager) KeepLocalTokenFresh(path string, stop <-chan struct{}) {
	m.keepFresh(func() error { return m.ProvisionLocalToken(path) }, stop)
}

func (m *Manager) keepFresh(provision func() error, stop <-chan struct{}) {
	interval := m.ttl / 2
	if interval <= 0 {
		interval = DefaultSessionTTL / 2
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := provision(); err != nil {
				// Not fatal: the existing token stays valid until its
				// own expiry, and the next tick tries again.
				fmt.Fprintf(os.Stderr, "could not refresh a local token: %v\n", err)
			}
		case <-stop:
			return
		}
	}
}

// RemoveLocalToken revokes the session and deletes the file. Safe to call
// when none was provisioned.
func (m *Manager) RemoveLocalToken() error { return m.removeCred(&m.local) }

func (m *Manager) removeCred(st *localTokenState) error {
	st.mu.Lock()
	tok := st.token
	path := st.path
	st.token = ""
	st.path = ""
	st.mu.Unlock()

	if tok != "" {
		m.Sessions.Revoke(tok)
	}
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ReadLocalToken reads a token written by ProvisionLocalToken. Used by
// P4wnP1_cli when no interactive login is cached. Returns "" with no error
// when the file does not exist, so a caller off-device just falls through to
// its normal "please log in" path.
func ReadLocalToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) || os.IsPermission(err) {
			return "", nil
		}
		return "", err
	}
	return string(b), nil
}
