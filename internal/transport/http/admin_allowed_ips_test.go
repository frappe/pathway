package http

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/observability"
	"github.com/frappe/pathway/internal/repository/memory"
	"github.com/frappe/pathway/internal/service/provisioning"
)

// The right token from outside the allowed ranges is refused, and is not the control plane speaking.
func TestAdminAnswersOnlyAllowedAddresses(t *testing.T) {
	logs := observability.Discard()
	server := New(config.Config{
		AdminToken:      "admin-token",
		AdminAllowedIPs: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")},
	}, Services{
		Provisioning: provisioning.New(memory.New().Repositories(), logs.Process),
	}, logs.Process)
	call := func(remote string) int {
		r := httptest.NewRequest(http.MethodGet, "/grove-admin/state-hash", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Grove-Admin-Token", "admin-token")
		w := httptest.NewRecorder()
		server.AdminHandler().ServeHTTP(w, r)
		return w.Code
	}

	if code := call("198.51.100.7:4000"); code != http.StatusForbidden {
		t.Errorf("outside the allowed ranges = %d, want 403", code)
	}
	if !server.ContactAt().IsZero() {
		t.Error("a refused address stamped the contact")
	}
	if code := call("203.0.113.9:4000"); code != http.StatusOK {
		t.Errorf("inside the allowed ranges = %d, want 200", code)
	}
}
