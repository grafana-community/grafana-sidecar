package provision

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeUsers is a Grafana with the single user "admin".
type fakeUsers struct {
	password          string
	checks, sets      int
	findErr, checkErr error
	setErr            error
	lastID            int64
}

func (f *fakeUsers) UserID(context.Context, string) (int64, error) { return 7, f.findErr }

func (f *fakeUsers) CheckPassword(_ context.Context, login, password string) (bool, error) {
	f.checks++
	return login == "admin" && password == f.password, f.checkErr
}

func (f *fakeUsers) SetPassword(_ context.Context, id int64, password string) error {
	f.sets++
	f.lastID = id

	if f.setErr == nil {
		f.password = password
	}

	return f.setErr
}

func newAdminPassword(users Users) *AdminPassword {
	return NewAdminPassword(users, slog.New(slog.DiscardHandler))
}

func TestAdminPassword(t *testing.T) {
	users := &fakeUsers{password: "old"}
	a := newAdminPassword(users)

	sync := func(password string) bool {
		t.Helper()
		t.Setenv(adminPasswordEnv, password)
		require.NoError(t, a.Stage(t.Context(), nil))

		changed, err := a.Publish(t.Context())
		require.NoError(t, err)

		return changed
	}

	assert.False(t, sync("old"), "a reset would end all sessions")
	assert.Zero(t, users.sets)

	assert.True(t, sync("new"))
	assert.Equal(t, "new", users.password)
	assert.Equal(t, int64(7), users.lastID)

	changed, err := a.Publish(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, 2, users.checks, "nothing is left to do")

	assert.Zero(t, a.Resync())
}

func TestAdminPasswordRetries(t *testing.T) {
	t.Setenv(adminPasswordEnv, "new")

	synctest.Test(t, func(t *testing.T) {
		users := &fakeUsers{findErr: errors.New("find"), checkErr: errors.New("check"), setErr: errors.New("set")}
		a := newAdminPassword(users)

		require.NoError(t, a.Stage(t.Context(), nil))

		publish := func(want error) {
			t.Helper()

			for range 10 {
				changed, err := a.Publish(t.Context())
				assert.False(t, changed)
				require.ErrorIs(t, err, want)
			}
		}

		publish(users.findErr)
		assert.Zero(t, users.checks)

		users.findErr = nil

		publish(users.checkErr)
		assert.Equal(t, 1, users.checks, "Grafana may have counted it as a failed login")
		assert.Zero(t, users.sets, "the password may be correct")

		time.Sleep(recheckError)

		users.checkErr = nil

		publish(users.setErr)
		assert.Equal(t, 2, users.checks, "Grafana would block the user")

		users.setErr = nil

		changed, err := a.Publish(t.Context())
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, "new", users.password)
	})
}

// Grafana also rejects the correct password of a blocked user, and refuses to
// set the same password again.
func TestAdminPasswordOfBlockedUser(t *testing.T) {
	t.Setenv(adminPasswordEnv, "right")

	synctest.Test(t, func(t *testing.T) {
		users := &fakeUsers{password: "blocked", setErr: errors.New("same password")}
		a := newAdminPassword(users)

		require.NoError(t, a.Stage(t.Context(), nil))

		_, err := a.Publish(t.Context())
		require.ErrorIs(t, err, users.setErr)

		users.password = "right"

		time.Sleep(recheckWrong)

		changed, err := a.Publish(t.Context())
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, 1, users.sets)
	})
}

func TestAdminPasswordError(t *testing.T) {
	users := &fakeUsers{}
	a := newAdminPassword(users)
	a.pending = &credentials{username: "admin", password: "outdated"}

	var partial *PartialError

	require.ErrorAs(t, a.Stage(t.Context(), nil), &partial, "Grafana has to start anyway")

	changed, err := a.Publish(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Zero(t, users.checks+users.sets)
}

func TestAdminCredentialsLikeGrafana(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(file, []byte(" file \n\n"), 0o600))

	for name, tt := range map[string]struct {
		env                      map[string]string
		username, password, want string
	}{
		"default user": {map[string]string{adminPasswordEnv: "x"}, "admin", "x", ""},
		"as it is":     {map[string]string{adminUserEnv: "boss", adminPasswordEnv: " x\n"}, "boss", " x\n", ""},
		"file":         {map[string]string{adminPasswordEnv + "__FILE": file}, "admin", " file ", ""},
		"expanded":     {map[string]string{adminPasswordEnv: "$__file{" + file + "}"}, "admin", "file", ""},
		"nothing":      {nil, "admin", "", adminPasswordEnv + " is empty or not set"},
		"both":         {map[string]string{adminPasswordEnv: "x", adminPasswordEnv + "__FILE": file}, "", "", "both"},
		"no file":      {map[string]string{adminPasswordEnv: "x", adminUserEnv + "__FILE": "/does/not/exist"}, "", "", "no such file"},
		"variable":     {map[string]string{adminPasswordEnv: "a${" + adminUserEnv + "}b", adminUserEnv: "x"}, "x", "axb", ""},
		"not UTF-8":    {map[string]string{adminPasswordEnv: "a\xffb"}, "", "", "not valid UTF-8"},
		"unknown":      {map[string]string{adminPasswordEnv: "$__env{DOES_NOT_EXIST}"}, "", "", "is not set"},
	} {
		t.Run(name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			username, password, err := adminCredentials()
			if tt.want != "" {
				require.ErrorContains(t, err, tt.want)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.username, username)
			assert.Equal(t, tt.password, password)
		})
	}
}

func TestAdminCredentialsChanges(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secret")
	write := func(content string) { require.NoError(t, os.WriteFile(file, []byte(content), 0o600)) }

	write("old")
	t.Setenv(adminPasswordEnv+"__FILE", file)

	synctest.Test(t, func(t *testing.T) {
		changes := 0
		c := NewAdminCredentials(func() { changes++ })
		assert.True(t, c.HasSynced())
		assert.Empty(t, c.Objects())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go c.Run(ctx)

		wait := func() int {
			time.Sleep(time.Minute)
			synctest.Wait()

			return changes
		}

		assert.Zero(t, wait())
		write("new")
		assert.Equal(t, 1, wait())
		require.NoError(t, os.Remove(file))
		assert.Equal(t, 1, wait(), "nothing is known about the password")
		write("new")
		assert.Equal(t, 1, wait())
	})
}
