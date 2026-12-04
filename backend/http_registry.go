package backend

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"

	"github.com/jackc/manifest/httpregistry"
	"github.com/jackc/tpr/backend/data"
)

type HTTPMetadata struct {
	Public bool `json:"public"`
}

// HTTPInventory uses the serving declarations without connecting to the database.
func HTTPInventory(testEndpoints bool) httpregistry.Inventory[HTTPMetadata] {
	return newHTTPRegistry(nil, nil, slog.New(slog.DiscardHandler), testEndpoints, "", true).Inventory()
}
func newHTTPRegistry(pool data.DB, mailer Mailer, logger *slog.Logger, testEndpoints bool, stripPrefix string, full bool) *httpregistry.Registry[HTTPMetadata] {
	compiler := func(spec httpregistry.Spec[HTTPMetadata]) ([]httpregistry.Stage, error) {
		if spec.Metadata.Public {
			return nil, nil
		}
		return []httpregistry.Stage{{Name: "require-session-user", Wrap: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if userFromContext(r.Context()) == nil {
					w.WriteHeader(403)
					fmt.Fprint(w, "Bad or missing X-Authentication header")
					return
				}
				next.ServeHTTP(w, r)
			})
		}}}, nil
	}
	cfg := httpregistry.Config{
		Log: httpregistry.SlogLog(logger),
		// Caddy proxies from the same host; believe its X-Forwarded-For so
		// rate limits and password reset requests see the real client.
		ClientIP: httpregistry.ClientIPConfig{TrustedProxies: []netip.Prefix{
			netip.MustParsePrefix("127.0.0.1/32"),
			netip.MustParsePrefix("::1/128"),
		}},
	}
	if full {
		cfg.Stages = []httpregistry.Stage{
			{Name: "load-session", Wrap: loadSession(pool)},
			{Name: "log-session-user", Wrap: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if user := userFromContext(r.Context()); user != nil {
						httpregistry.AddLogAttrs(r.Context(),
							slog.String("user_id", user.ID.String),
							slog.String("username", user.Name.String),
						)
					}
					next.ServeHTTP(w, r)
				})
			}},
		}
	}
	registry := httpregistry.New(compiler, cfg)
	if full {
		registry.Handle(httpregistry.Spec[HTTPMetadata]{Method: "GET", Path: "/health", Metadata: HTTPMetadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "ok")
		})))
	}
	handle := func(method, path string, public bool, h EnvHandlerFunc) {
		registry.Handle(httpregistry.Spec[HTTPMetadata]{Method: method, Path: strings.TrimPrefix(path, stripPrefix), Metadata: HTTPMetadata{Public: public}}, httpregistry.Custom(EnvHandler(pool, mailer, logger, h)))
	}
	handle("POST", "/api/register", true, RegisterHandler)
	handle("POST", "/api/sessions", true, CreateSessionHandler)
	handle("DELETE", "/api/sessions/{id}", false, DeleteSessionHandler)
	handle("POST", "/api/subscriptions", false, CreateSubscriptionHandler)
	handle("DELETE", "/api/subscriptions/{id}", false, DeleteSubscriptionHandler)
	handle("POST", "/api/request_password_reset", true, RequestPasswordResetHandler)
	handle("POST", "/api/reset_password", true, ResetPasswordHandler)
	handle("GET", "/api/feeds", false, GetFeedsHandler)
	// OPML uploads were never capped before; allow more than the 1 MiB default.
	registry.Handle(httpregistry.Spec[HTTPMetadata]{Method: "POST", Path: strings.TrimPrefix("/api/feeds/import", stripPrefix), Metadata: HTTPMetadata{Public: false}, Request: httpregistry.RequestPolicy{MaxBodyBytes: 10 << 20}}, httpregistry.Custom(EnvHandler(pool, mailer, logger, ImportFeedsHandler)))
	handle("GET", "/api/feeds.xml", false, ExportFeedsHandler)
	handle("GET", "/api/items/unread", false, GetUnreadItemsHandler)
	handle("POST", "/api/items/unread/mark_multiple_read", false, MarkMultipleItemsReadHandler)
	handle("DELETE", "/api/items/unread/{id}", false, MarkItemReadHandler)
	handle("GET", "/api/items/archived", false, GetArchivedItemsHandler)
	handle("GET", "/api/account", false, GetAccountHandler)
	handle("PATCH", "/api/account", false, UpdateAccountHandler)
	registerTestEndpoints(registry, pool, logger, testEndpoints, strings.TrimPrefix("/api", stripPrefix))
	return registry
}
