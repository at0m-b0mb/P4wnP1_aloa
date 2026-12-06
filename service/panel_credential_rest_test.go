package service

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mame82/P4wnP1_aloa/service/auth"
)

// The JSON API is what the panel actually uses; the panel credential must be
// held to its allowlist here too, and kept off every non-RPC route.
func TestPanelCredentialOverJSONAPI(t *testing.T) {
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := auth.NewManager(store, auth.NewSessions(), time.Hour)
	t.Cleanup(mgr.Close)
	path := filepath.Join(t.TempDir(), "p4", "panel.token")
	if err := mgr.ProvisionPanelToken(path); err != nil {
		t.Fatal(err)
	}
	tok, _ := os.ReadFile(path)
	a := &apiHandler{authMgr: mgr}

	try := func(method, p string) int {
		r := httptest.NewRequest(method, p, nil)
		r.Host = "172.16.0.1:8000"
		r.Header.Set(auth.HTTPAuthHeader, "Bearer "+string(tok))
		w := httptest.NewRecorder()
		if _, ok := a.authenticate(w, r); ok {
			return http.StatusOK
		}
		return w.Code
	}
	if c := try("POST", "/rpc/GetWiFiState"); c != http.StatusOK {
		t.Errorf("GetWiFiState = %d; the panel must keep working", c)
	}
	for _, p := range []string{"/rpc/FSWriteFile", "/rpc/DeployTriggerActionSetAdd", "/rpc/FireActionGroupSend",
		"/rpc", "/events", "/panel.png", "/panel/press"} {
		if c := try("POST", p); c != http.StatusForbidden {
			t.Errorf("%s with the panel credential = %d, want 403", p, c)
		}
	}
}
