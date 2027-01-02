package nylas

import (
	"context"
	"net/http"
	"net/url"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

func (c *client) RevokeGrant(ctx context.Context, grantID string) error {
	err := c.do(ctx, http.MethodDelete, "/v3/grants/"+url.PathEscape(grantID), nil, nil, nil)
	if ierr.IsNotFound(err) {
		return nil
	}

	return err
}

func (c *client) AuthorizationURL(query url.Values) string {
	return c.baseURL + "/v3/connect/auth?" + query.Encode()
}

// ExchangeCode sends the API key as the client secret, in the body only.
func (c *client) ExchangeCode(ctx context.Context, clientID, code, redirectURI string) (string, error) {
	body := exchangeCodeRequest{
		ClientID:     clientID,
		ClientSecret: c.apiKey,
		GrantType:    "authorization_code",
		Code:         code,
		RedirectURI:  redirectURI,
	}

	var out exchangeCodeResponse
	if err := c.do(ctx, http.MethodPost, "/v3/connect/token", body, map[string]string{"Authorization": ""}, &out); err != nil {
		return "", err
	}

	if out.GrantID == "" {
		return "", ierr.NewError("nylas returned no grant id").Mark(ierr.ErrHTTPClient)
	}

	return out.GrantID, nil
}

func (c *client) GetGrant(ctx context.Context, grantID string) (*Grant, error) {
	var out grantResponse
	if err := c.do(ctx, http.MethodGet, "/v3/grants/"+url.PathEscape(grantID), nil, nil, &out); err != nil {
		return nil, err
	}

	if out.Data.Email == "" {
		return nil, ierr.NewError("nylas grant has no email address").Mark(ierr.ErrHTTPClient)
	}

	return &out.Data, nil
}
