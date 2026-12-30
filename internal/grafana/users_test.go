package grafana

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

func TestUsers(t *testing.T) {
	t.Parallel()

	var calls []string

	status := http.StatusOK
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string

		_ = json.NewDecoder(r.Body).Decode(&body)
		call := r.Method + " " + r.URL.String() + " " + body["user"] + body["password"]

		if cookie, err := r.Cookie("session"); err == nil {
			call += cookie.Value
		}

		calls = append(calls, call)

		// Only the login form may be used without the credentials of the sidecar.
		anonymous := r.URL.Path == "/login" || r.URL.Path == "/logout"
		assert.Equal(t, anonymous, r.Header.Get("Authorization") == "", call)

		switch r.URL.Path {
		case "/api/users/lookup":
			_, _ = w.Write([]byte(`{"id": 7, "login": "Admin", "email": "a@b"}`))
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc"})
			w.WriteHeader(status)
		}
	})
	client := newClient(t, url, func(c *config.Grafana) { c.TokenFile = secret(t, "jwt") })

	id, err := client.UserID(t.Context(), "admin")
	require.NoError(t, err)
	assert.Equal(t, int64(7), id)

	_, err = client.UserID(t.Context(), "a@b")
	require.ErrorContains(t, err, `no user has the login name "a@b"`)

	ok, err := client.CheckPassword(t.Context(), "admin", "pass")
	require.NoError(t, err)
	assert.True(t, ok)

	status = http.StatusUnauthorized
	ok, err = client.CheckPassword(t.Context(), "admin", "pass")
	require.NoError(t, err)
	assert.False(t, ok)

	status = http.StatusBadRequest
	_, err = client.CheckPassword(t.Context(), "admin", "pass")
	require.ErrorContains(t, err, "POST /login: unexpected status 400")

	require.NoError(t, client.SetPassword(t.Context(), 7, "new"))

	assert.Equal(t, []string{
		"GET /api/users/lookup?loginOrEmail=admin ",
		"GET /api/users/lookup?loginOrEmail=a%40b ",
		"POST /login adminpass",
		"GET /logout abc",
		"POST /login adminpass",
		"POST /login adminpass",
		"PUT /api/admin/users/7/password new",
	}, calls)

	client = newClient(t, "http://127.0.0.1:1", nil)
	_, err = client.UserID(t.Context(), "admin")
	require.ErrorIs(t, err, ErrUnavailable)
	_, err = client.CheckPassword(t.Context(), "admin", "pass")
	require.ErrorContains(t, err, "refused")
}
