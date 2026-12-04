package backend

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/tpr/backend/core"
	"github.com/stretchr/testify/require"
)

func TestHTTPRegistryPolicies(t *testing.T) {
	t.Setenv("TEST_ENDPOINTS", "")
	server, err := NewAppServer(HTTPConfig{}, nil, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	inventory := HTTPInventory(false)
	require.Len(t, inventory.Endpoints, 22)
	for _, e := range inventory.Endpoints {
		require.Contains(t, e.Stages, "load-session")
		if e.Path == "/api/feeds/import" {
			require.EqualValues(t, 10<<20, e.Request.MaxBodyBytes)
		} else {
			require.EqualValues(t, 1<<20, e.Request.MaxBodyBytes)
		}
		if e.When != nil {
			require.False(t, e.Enabled)
			require.Equal(t, "test-endpoints", e.When.Name)
		}
		if e.Metadata.Public {
			continue
		}
		require.Contains(t, e.Stages, "require-session-user")
		t.Run(e.Method+e.Path, func(t *testing.T) {
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequest(e.Method, strings.ReplaceAll(e.Path, "{id}", "1"), nil))
			require.Equal(t, 403, w.Code)
			require.Equal(t, "Bad or missing X-Authentication header", w.Body.String())
			require.NotEmpty(t, w.Header().Get("X-Request-Id"))
		})
	}
	authPaths := []string{"/api/sessions", "/api/register", "/api/request_password_reset"}
	for _, e := range inventory.Endpoints {
		if e.Method == "POST" && slices.Contains(authPaths, e.Path) {
			require.Equal(t, []string{"default", "auth"}, e.Request.RateLimits, e.Path)
		} else {
			require.Equal(t, []string{"default"}, e.Request.RateLimits, e.Path)
		}
	}
	require.Equal(t, 64, inventory.RateLimit.ClientIPv6Prefix)
	for _, e := range HTTPInventory(true).Endpoints {
		require.True(t, e.Enabled)
		require.Equal(t, []string{"default"}, e.Request.RateLimits, e.Path)
	}
	for _, path := range []string{"/api/test/reset-db", "/api/test/users", "/api/test/feeds", "/api/test/items", "/api/test/query"} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest("POST", path, nil))
		require.Equal(t, 404, w.Code)
	}
	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	require.Equal(t, 200, w.Code)
	require.Equal(t, "ok", w.Body.String())
}
func TestHTTPJSONRemainsLenient(t *testing.T) {
	w := httptest.NewRecorder()
	RegisterHandler(w, httptest.NewRequest("POST", "/api/register", bytes.NewBufferString(`{"Name":"reader","Password":"short","extra":true}`)), &environment{})
	require.Equal(t, 422, w.Code)
	require.Equal(t, "password must be at least 8 characters\n", w.Body.String())
}
func TestDeleteSessionCannotRevokeAnotherReader(t *testing.T) {
	pool := newConnPool(t)
	c := core.New(pool, nil, testLogger())
	first, err := core.Register.Call(context.Background(), c, core.Registration{Name: "first", Password: "password"})
	require.NoError(t, err)
	second, err := core.Register.Call(context.Background(), c, core.Registration{Name: "second", Password: "password"})
	require.NoError(t, err)
	server, err := NewAppServer(HTTPConfig{}, pool, nil, testLogger())
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+second.SessionID, nil)
	req.Header.Set("X-Authentication", first.SessionID)
	server.ServeHTTP(httptest.NewRecorder(), req)
	for _, token := range []string{first.SessionID, second.SessionID} {
		req := httptest.NewRequest("GET", "/api/account", nil)
		req.Header.Set("X-Authentication", token)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/sessions/"+first.SessionID, nil)
	req.Header.Set("X-Authentication", first.SessionID)
	server.ServeHTTP(httptest.NewRecorder(), req)
	req = httptest.NewRequest("GET", "/api/account", nil)
	req.Header.Set("X-Authentication", first.SessionID)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)
	require.Equal(t, 403, w.Code)
}

func TestAuthEndpointsAreRateLimitedPerClient(t *testing.T) {
	t.Setenv("TEST_ENDPOINTS", "")
	pool := newConnPool(t)
	server, err := NewAppServer(HTTPConfig{}, pool, nil, testLogger())
	require.NoError(t, err)
	login := func(remoteAddr, forwardedFor string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/sessions", bytes.NewBufferString(`{"name":"nobody","password":"wrong"}`))
		req.RemoteAddr = remoteAddr
		if forwardedFor != "" {
			req.Header.Set("X-Forwarded-For", forwardedFor)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		return w
	}
	// Through Caddy on loopback, X-Forwarded-For names the client.
	for range 5 {
		require.NotEqual(t, http.StatusTooManyRequests, login("127.0.0.1:5000", "203.0.113.7").Code)
	}
	w := login("127.0.0.1:5000", "203.0.113.7")
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	// Another client behind the same proxy has its own bucket.
	require.NotEqual(t, http.StatusTooManyRequests, login("127.0.0.1:5000", "203.0.113.8").Code)
	// A direct peer cannot pick its bucket by forging X-Forwarded-For.
	for range 5 {
		require.NotEqual(t, http.StatusTooManyRequests, login("198.51.100.1:5000", "203.0.113.9").Code)
	}
	require.Equal(t, http.StatusTooManyRequests, login("198.51.100.1:5000", "203.0.113.10").Code)
	// An IPv6 client cannot escape by rotating addresses within its /64.
	for i := range 5 {
		require.NotEqual(t, http.StatusTooManyRequests, login("127.0.0.1:5000", fmt.Sprintf("2001:db8:1:2::%x", i+1)).Code)
	}
	require.Equal(t, http.StatusTooManyRequests, login("127.0.0.1:5000", "2001:db8:1:2:ffff:ffff:ffff:ffff").Code)
	// The neighboring /64 is another client.
	require.NotEqual(t, http.StatusTooManyRequests, login("127.0.0.1:5000", "2001:db8:1:3::1").Code)
}
