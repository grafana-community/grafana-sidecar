package grafana

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// UserID returns the ID of the user with the given login name.
func (c *Client) UserID(ctx context.Context, login string) (int64, error) {
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}

	path := "/api/users/lookup?loginOrEmail=" + url.QueryEscape(login)
	if err := do(ctx, c.http, http.MethodGet, c.baseURL, path, nil, &user); err != nil {
		return 0, err
	}

	// Grafana also finds users by their email address.
	if !strings.EqualFold(user.Login, login) {
		return 0, fmt.Errorf("no user has the login name %q", login)
	}

	return user.ID, nil
}

// CheckPassword reports whether a user can log in with the password. It uses
// the login form, because basic authentication can be disabled, and because its
// errors look the same as those of missing credentials.
//
// Grafana locks the user after a few wrong passwords, so don't repeat it.
func (c *Client) CheckPassword(ctx context.Context, login, password string) (bool, error) {
	const path = "/login"

	req, err := newRequest(ctx, http.MethodPost, c.baseURL+path, map[string]string{"user": login, "password": password})
	if err != nil {
		return false, err
	}

	res, err := c.anonymous.Do(req)
	if err != nil {
		return false, err
	}

	defer func() { _ = res.Body.Close() }()

	switch res.StatusCode {
	case http.StatusOK:
		c.logout(ctx, res.Cookies())
		return true, nil
	case http.StatusUnauthorized:
		return false, nil
	default:
		return false, statusError(http.MethodPost, path, res)
	}
}

// logout ends the session of CheckPassword. If that fails, it expires.
func (c *Client) logout(ctx context.Context, cookies []*http.Cookie) {
	req, err := newRequest(ctx, http.MethodGet, c.baseURL+"/logout", nil)
	if err != nil {
		return
	}

	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}

	if res, err := c.anonymous.Do(req); err == nil {
		_ = res.Body.Close()
	}
}

// SetPassword changes the password of a user, which ends all sessions of the user.
func (c *Client) SetPassword(ctx context.Context, userID int64, password string) error {
	path := fmt.Sprintf("/api/admin/users/%d/password", userID)

	return do(ctx, c.http, http.MethodPut, c.baseURL, path, map[string]string{"password": password}, nil)
}
