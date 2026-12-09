package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/golang-jwt/jwt/v4"
	"github.com/nedpals/supabase-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestSupabaseAuth() *supabaseAuth {
	return &supabaseAuth{
		AuthConfig: config.AuthConfig{
			Secret: "test-secret-key-32-bytes-minimum!",
		},
	}
}

func TestSupabaseDevTokenEnvironmentID(t *testing.T) {
	a := newTestSupabaseAuth()

	t.Run("extracts top-level environment_id", func(t *testing.T) {
		token, _, err := a.GenerateDevToken("tenant_123", "env_123", "user_123", "dev@example.com", 1)
		require.NoError(t, err)

		claims, err := a.ValidateToken(context.Background(), token)
		require.NoError(t, err)
		assert.Equal(t, "env_123", claims.EnvironmentID)
	})

	t.Run("allows an omitted environment_id", func(t *testing.T) {
		token, _, err := a.GenerateDevToken("tenant_123", "", "user_123", "dev@example.com", 1)
		require.NoError(t, err)

		claims, err := a.ValidateToken(context.Background(), token)
		require.NoError(t, err)
		assert.Empty(t, claims.EnvironmentID)
	})

	t.Run("ignores a non-string environment_id", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub":            "user_123",
			"email":          "dev@example.com",
			"environment_id": 123,
			"app_metadata": map[string]interface{}{
				"tenant_id": "tenant_123",
			},
		})
		signed, err := token.SignedString([]byte(a.AuthConfig.Secret))
		require.NoError(t, err)

		claims, err := a.ValidateToken(context.Background(), signed)
		require.NoError(t, err)
		assert.Empty(t, claims.EnvironmentID)
	})
}

func TestSupabaseRemoveUser(t *testing.T) {
	testLogger, err := logger.NewLogger(&config.Configuration{})
	require.NoError(t, err)

	newAuth := func(handler http.HandlerFunc) (*supabaseAuth, *httptest.Server) {
		srv := httptest.NewServer(handler)
		authConfig := config.AuthConfig{Secret: "test-secret-key-32-bytes-minimum!"}
		authConfig.Supabase.ServiceKey = "service-key"
		return &supabaseAuth{
			AuthConfig: authConfig,
			client:     supabase.CreateClient(srv.URL, authConfig.Supabase.ServiceKey),
			logger:     testLogger,
		}, srv
	}

	t.Run("fetches then deletes the user via the admin API", func(t *testing.T) {
		var gotMethods []string
		var gotPaths []string
		var gotAuth []string
		a, srv := newAuth(func(w http.ResponseWriter, r *http.Request) {
			gotMethods = append(gotMethods, r.Method)
			gotPaths = append(gotPaths, r.URL.Path)
			gotAuth = append(gotAuth, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": "user_123"})
		})
		defer srv.Close()

		err := a.RemoveUser(context.Background(), "user_123")
		require.NoError(t, err)

		require.Equal(t, []string{http.MethodGet, http.MethodDelete}, gotMethods)
		assert.Equal(t, "/auth/v1/admin/users/user_123", gotPaths[0])
		assert.Equal(t, "/auth/v1/admin/users/user_123", gotPaths[1])
		assert.Equal(t, "Bearer service-key", gotAuth[1])
	})

	t.Run("succeeds without deleting when the user is already gone from Supabase", func(t *testing.T) {
		var sawDelete bool
		a, srv := newAuth(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				sawDelete = true
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 404, "msg": "not found"})
		})
		defer srv.Close()

		err := a.RemoveUser(context.Background(), "user_123")
		require.NoError(t, err)
		assert.False(t, sawDelete, "delete must not be attempted once the lookup shows the user is already gone")
	})

	t.Run("fails without deleting when the lookup errors for a reason other than not-found", func(t *testing.T) {
		var sawDelete bool
		a, srv := newAuth(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				sawDelete = true
			}
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 500, "msg": "boom"})
		})
		defer srv.Close()

		err := a.RemoveUser(context.Background(), "user_123")
		require.Error(t, err)
		assert.False(t, sawDelete, "delete must not be attempted when the user lookup fails")
	})

	t.Run("propagates a failed delete", func(t *testing.T) {
		a, srv := newAuth(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 500, "msg": "boom"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": "user_123"})
		})
		defer srv.Close()

		err := a.RemoveUser(context.Background(), "user_123")
		require.Error(t, err)
	})
}

func newSupabaseTestServer(t *testing.T, handler http.HandlerFunc) *supabaseAuth {
	t.Helper()
	testLogger, err := logger.NewLogger(&config.Configuration{})
	require.NoError(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	authConfig := config.AuthConfig{Secret: "test-secret-key-32-bytes-minimum!"}
	authConfig.Supabase.ServiceKey = "service-key"
	return &supabaseAuth{
		AuthConfig: authConfig,
		client:     supabase.CreateClient(srv.URL, authConfig.Supabase.ServiceKey),
		logger:     testLogger,
	}
}

func TestSupabaseUserInvite(t *testing.T) {
	ctx := context.WithValue(context.Background(), types.CtxTenantID, "tenant_123")

	tests := []struct {
		name         string
		req          UserInviteRequest
		wantPassword bool
		wantConfirm  bool
		wantUserMeta map[string]interface{}
	}{
		{
			name:         "a password invite confirms the account and returns the password",
			req:          UserInviteRequest{Email: "sam@acme.com"},
			wantPassword: true,
			wantConfirm:  true,
		},
		{
			name: "an email invite leaves the account unconfirmed with no password",
			req: UserInviteRequest{
				Email:       "sam@acme.com",
				EmailInvite: true,
				TenantName:  "Acme",
				InvitedBy:   "admin@acme.com",
			},
			wantUserMeta: map[string]interface{}{"tenant_name": "Acme", "invited_by": "admin@acme.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]interface{}
			a := newSupabaseTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/auth/v1/admin/users", r.URL.Path)
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": "supabase-user-1", "email": "sam@acme.com"})
			})

			resp, err := a.UserInvite(ctx, tt.req)
			require.NoError(t, err)

			assert.Equal(t, "supabase-user-1", resp.ID)
			assert.Equal(t, "sam@acme.com", body["email"])
			assert.Equal(t, tt.wantConfirm, body["email_confirm"])
			assert.Equal(t, map[string]interface{}{"tenant_id": "tenant_123"}, body["app_metadata"])
			if tt.wantPassword {
				assert.NotEmpty(t, resp.Password)
				assert.Equal(t, resp.Password, body["password"])
			} else {
				assert.Empty(t, resp.Password)
				assert.Nil(t, body["password"])
			}
			if tt.wantUserMeta != nil {
				assert.Equal(t, tt.wantUserMeta, body["user_metadata"])
			}
		})
	}
}

func TestSupabaseSendInvite(t *testing.T) {
	t.Run("posts the email to the invite endpoint with the redirect", func(t *testing.T) {
		var gotPath, gotRedirect, gotAuth, gotAPIKey string
		var body map[string]interface{}
		a := newSupabaseTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotRedirect = r.URL.Query().Get("redirect_to")
			gotAuth = r.Header.Get("Authorization")
			gotAPIKey = r.Header.Get("apikey")
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			w.WriteHeader(http.StatusOK)
		})

		err := a.SendInvite(context.Background(), "sam@acme.com", "https://app.example/accept-invite")
		require.NoError(t, err)

		assert.Equal(t, "/auth/v1/invite", gotPath)
		assert.Equal(t, "https://app.example/accept-invite", gotRedirect)
		assert.Equal(t, map[string]interface{}{"email": "sam@acme.com"}, body)
		assert.Equal(t, "Bearer service-key", gotAuth)
		assert.Equal(t, "service-key", gotAPIKey)
	})

	t.Run("a rate limit is too many requests", func(t *testing.T) {
		a := newSupabaseTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 429, "msg": "email rate limit exceeded"})
		})

		err := a.SendInvite(context.Background(), "sam@acme.com", "https://app.example/accept-invite")
		require.Error(t, err)
		assert.True(t, ierr.IsTooManyRequests(err))
	})

	t.Run("another failure is a system error carrying Supabase's reason", func(t *testing.T) {
		a := newSupabaseTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 500, "msg": "smtp down"})
		})

		err := a.SendInvite(context.Background(), "sam@acme.com", "https://app.example/accept-invite")
		require.Error(t, err)
		assert.True(t, ierr.IsSystem(err))
		assert.Contains(t, cerrors.FlattenHints(err), "smtp down")
	})
}

func TestSupabaseEmailConfirmed(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantFound func(error) bool
	}{
		{name: "no account with Supabase is not found", status: http.StatusNotFound, wantFound: ierr.IsNotFound},
		{name: "any other failure is a system error", status: http.StatusInternalServerError, wantFound: ierr.IsSystem},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newSupabaseTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": tt.status, "msg": "boom"})
			})

			confirmed, err := a.EmailConfirmed(context.Background(), "user_01sso")

			require.Error(t, err)
			assert.False(t, confirmed)
			assert.True(t, tt.wantFound(err))
		})
	}
}
