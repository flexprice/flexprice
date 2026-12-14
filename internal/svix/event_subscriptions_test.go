package svix

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
)

func TestAppSubscriptions_Has(t *testing.T) {
	all := newAppSubscriptions()
	all.addEndpoint(nil) // empty filterTypes = subscribe to every event
	if !all.has("anything.happened") {
		t.Fatalf("empty filterTypes must match every event type")
	}

	filtered := newAppSubscriptions()
	filtered.addEndpoint([]string{"invoice.created"})
	if !filtered.has("invoice.created") {
		t.Fatalf("filtered set must match listed type")
	}
	if filtered.has("invoice.voided") {
		t.Fatalf("filtered set must not match unlisted type")
	}

	var nilSubs *appSubscriptions
	if nilSubs.has("x") {
		t.Fatalf("nil subscriptions must not match")
	}
	nilSubs.addEndpoint([]string{"x"}) // must not panic
}

func TestDashboardAccessRequestSetsExpiry(t *testing.T) {
	req := dashboardAccessRequest()
	if req.Expiry == nil || *req.Expiry != dashboardAccessExpirySeconds {
		t.Fatalf("expected expiry %d, got %v", dashboardAccessExpirySeconds, req.Expiry)
	}
}

func TestGetOrCreateApplication(t *testing.T) {
	tests := []struct {
		name         string
		createStatus int
		want         string
		wantErr      bool
	}{
		{name: "created", createStatus: http.StatusCreated, want: "app_svix_id"},
		{name: "created concurrently", createStatus: http.StatusConflict, want: "tenant_1_env_1"},
		{name: "create fails", createStatus: http.StatusInternalServerError, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"code":"not_found","detail":"Entity not found"}`))
					return
				}
				w.WriteHeader(tt.createStatus)
				_, _ = w.Write([]byte(`{"id":"app_svix_id","name":"tenant_1_env_1","uid":"tenant_1_env_1","createdAt":"2026-12-06T00:00:00Z","updatedAt":"2026-12-06T00:00:00Z","metadata":{}}`))
			}))
			defer server.Close()

			cfg := &config.Configuration{}
			cfg.Webhook.Svix = config.Svix{Enabled: true, AuthToken: "testsk_token", BaseURL: server.URL}
			client, err := NewClient(cfg, nil)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			got, err := client.GetOrCreateApplication(context.Background(), "tenant_1", "env_1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("appID = %q, want %q", got, tt.want)
			}
		})
	}
}
