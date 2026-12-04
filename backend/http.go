package backend

import (
	"context"
	"encoding/hex"
	"log/slog"
	"net/http"
	"os"

	"github.com/jackc/tpr/backend/core"
	"github.com/jackc/tpr/backend/data"
)

func userFromContext(ctx context.Context) *data.User { return core.User(ctx) }

func loadSession(pool data.DB) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := getUserFromSession(r, pool)
			if user != nil {
				ctx := core.WithUser(r.Context(), user)
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	}
}

type EnvHandlerFunc func(w http.ResponseWriter, req *http.Request, env *environment)

func EnvHandler(pool data.DB, mailer Mailer, logger *slog.Logger, f EnvHandlerFunc) http.Handler {
	c := core.New(pool, mailer, logger)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		user := userFromContext(req.Context())
		env := &environment{user: user, pool: pool, mailer: mailer, logger: logger, core: c}
		f(w, req, env)
	})
}

// NewHandler returns the application's complete HTTP handler.
func NewHandler(pool data.DB, mailer Mailer, logger *slog.Logger) http.Handler {
	return newHTTPRegistry(pool, mailer, logger, os.Getenv("TEST_ENDPOINTS") == "true", "", true).Handler()
}

type environment struct {
	core   *core.Core
	user   *data.User
	pool   data.DB
	logger *slog.Logger
	mailer Mailer
}

func NewAPIHandler(pool data.DB, mailer Mailer, logger *slog.Logger) http.Handler {
	return newHTTPRegistry(pool, mailer, logger, os.Getenv("TEST_ENDPOINTS") == "true", "/api", false).Handler()
}

func getUserFromSession(req *http.Request, pool data.DB) *data.User {
	token := req.Header.Get("X-Authentication")
	if token == "" {
		token = req.FormValue("session")
	}

	if token == "" {
		return nil
	}
	var sessionID []byte
	sessionID, err := hex.DecodeString(token)
	if err != nil {
		return nil
	}

	// TODO - this could be an error from no records found -- or the connection could be dead or we could have a syntax error...
	user, err := data.SelectUserBySessionID(req.Context(), pool, sessionID)
	if err != nil {
		return nil
	}

	return user
}
