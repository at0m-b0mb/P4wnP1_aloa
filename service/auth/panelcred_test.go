package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func panelToken(t *testing.T, m *Manager) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "p4wnp1", "panel.token")
	if err := m.ProvisionPanelToken(path); err != nil {
		t.Fatalf("ProvisionPanelToken: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("panel token file mode = %v (%v), want 0600", st.Mode().Perm(), err)
	}
	b, _ := os.ReadFile(path)
	return string(b)
}

// The security property: a copy of the panel token in a desktop user's home
// must not be a way to run code as root. FSWriteFile + a bash trigger is that
// way, so the panel credential must not reach either.
func TestPanelCredentialIsLimitedToThePanelsRPCs(t *testing.T) {
	m := testManager(t)
	tok := panelToken(t, m)

	call := func(full string) error {
		ctx := metadata.NewIncomingContext(context.Background(),
			metadata.Pairs(MetadataAuthKey, "Bearer "+tok))
		_, err := UnaryInterceptor(m)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: full},
			func(ctx context.Context, req interface{}) (interface{}, error) { return "ok", nil })
		return err
	}
	for _, allowed := range []string{"GetWiFiState", "HIDRunScriptJob", "DeployStoredWifiSettings"} {
		if err := call("/P4wnP1_grpc.P4WNP1/" + allowed); err != nil {
			t.Errorf("%s refused for the panel: %v", allowed, err)
		}
	}
	for _, refused := range []string{"FSWriteFile", "DeployTriggerActionSetAdd", "StoreTriggerActionSet",
		"FireActionGroupSend", "DeployEthernetInterfaceSettings", "HIDRunScript", "FSReadFile"} {
		if err := call("/P4wnP1_grpc.P4WNP1/" + refused); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s with the panel credential = %v, want PermissionDenied", refused, err)
		}
	}

	// Streams (the event bus) are refused outright.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(MetadataAuthKey, "Bearer "+tok))
	err := StreamInterceptor(m)(nil, &fakeStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: "/P4wnP1_grpc.P4WNP1/EventListen"},
		func(srv interface{}, ss grpc.ServerStream) error { return nil })
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("stream with the panel credential = %v, want PermissionDenied", err)
	}

	// And it cannot list or end other sessions.
	for _, path := range []string{"/sessions", "/sessions/revoke"} {
		method := "GET"
		if strings.HasSuffix(path, "revoke") {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(`{"id":"x"}`))
		r.Header.Set(HTTPAuthHeader, "Bearer "+tok)
		w := httptest.NewRecorder()
		if path == "/sessions" {
			handleListSessions(m, w, r)
		} else {
			handleRevokeSession(m, w, r)
		}
		if w.Code != http.StatusForbidden {
			t.Errorf("%s with the panel credential = %d, want 403", path, w.Code)
		}
	}
}

// A human session is NOT limited: the console keeps doing everything.
func TestOrdinarySessionsAreNotLimited(t *testing.T) {
	m := testManager(t)
	sess, err := m.Sessions.Mint("admin", m.ttl)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(MetadataAuthKey, "Bearer "+sess.Token))
	_, err = UnaryInterceptor(m)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/P4wnP1_grpc.P4WNP1/FSWriteFile"},
		func(ctx context.Context, req interface{}) (interface{}, error) { return "ok", nil })
	if err != nil {
		t.Errorf("FSWriteFile for an admin session = %v; the console must keep working", err)
	}
}

func TestPanelUsernameIsReserved(t *testing.T) {
	m := testManager(t)
	if err := m.Store.SetPassword(PanelUsername, "a-long-enough-password"); err == nil {
		t.Error("a human account named \"panel\" was created; its sessions would be mislabelled")
	}
}

// Re-issuing after "revoke all" must repair the panel's credential too, or a
// password change leaves the panel with "No service" until the next refresh.
func TestPanelTokenIsReissuedAfterRevokeAll(t *testing.T) {
	m := testManager(t)
	old := panelToken(t, m)
	m.Sessions.RevokeAll()
	m.ReprovisionLocalTokenIfConfigured()
	if _, err := m.ValidateToken(old); err == nil {
		t.Error("the revoked panel token still validates")
	}
	m.panel.mu.Lock()
	cur := m.panel.token
	m.panel.mu.Unlock()
	if cur == "" || cur == old {
		t.Fatal("no new panel token was issued")
	}
	if _, err := m.ValidateToken(cur); err != nil {
		t.Errorf("the re-issued panel token does not validate: %v", err)
	}
}
