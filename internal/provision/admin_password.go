package provision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/grafana-community/grafana-sidecar/internal/kube"
	"github.com/grafana-community/grafana-sidecar/internal/secretfile"
)

// Users is the part of the Grafana API that AdminPassword needs.
type Users interface {
	UserID(ctx context.Context, login string) (int64, error)
	CheckPassword(ctx context.Context, login, password string) (bool, error)
	SetPassword(ctx context.Context, userID int64, password string) error
}

// AdminPassword sets the password of a Grafana user to the one that Grafana is configured with.
// Grafana itself only reads the admin password when it creates its database.
type AdminPassword struct {
	users  Users
	logger *slog.Logger

	// pending is nil if there is nothing to do.
	pending *credentials
}

type credentials struct {
	username, password string
	// wrong means that Grafana has rejected the password. It must not be tried
	// again, because Grafana locks the user after a few attempts.
	wrong bool
}

// NewAdminPassword creates an AdminPassword.
func NewAdminPassword(users Users, logger *slog.Logger) *AdminPassword {
	return &AdminPassword{users: users, logger: logger}
}

// Stage reads the credentials. Problems with them must not keep Grafana from
// starting, so they are a PartialError.
func (a *AdminPassword) Stage(context.Context, []kube.Object) error {
	a.pending = nil

	username, password, err := adminCredentials()
	if err != nil {
		return &PartialError{Err: err}
	}

	a.pending = &credentials{username: username, password: password}

	return nil
}

const (
	adminUserEnv     = "GF_SECURITY_ADMIN_USER"
	adminPasswordEnv = "GF_SECURITY_ADMIN_PASSWORD" //nolint:gosec // Only a name.
	// fileSuffix is a feature of the shell script in the container images of
	// Grafana. The distroless ones don't have it.
	fileSuffix = "__FILE"

	credentialsInterval = 10 * time.Second
)

// adminCredentials reads the same environment variables as Grafana.
func adminCredentials() (username, password string, err error) {
	username, userErr := grafanaEnv(adminUserEnv)
	password, passwordErr := grafanaEnv(adminPasswordEnv)

	if passwordErr == nil && password == "" {
		passwordErr = fmt.Errorf("%s is empty or not set", adminPasswordEnv)
	}

	return cmp.Or(username, "admin"), password, errors.Join(userErr, passwordErr)
}

// grafanaEnv returns exactly the value that Grafana uses. In particular, only a
// file loses the line breaks at its end.
func grafanaEnv(name string) (string, error) {
	value, path := os.Getenv(name), os.Getenv(name+fileSuffix)

	if path != "" {
		if value != "" {
			return "", fmt.Errorf("both %s and %s are set", name, name+fileSuffix)
		}

		raw, err := os.ReadFile(path) //nolint:gosec // Explicitly configured.
		if err != nil {
			return "", fmt.Errorf("%s: %w", name+fileSuffix, err)
		}

		value = strings.TrimRight(string(raw), "\n")
	}

	value, err := secretfile.Expand(value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}

	return value, nil
}

// AdminCredentials notices changes of the files that the credentials of
// AdminPassword come from.
type AdminCredentials struct{ onChange func() }

// NewAdminCredentials creates AdminCredentials.
func NewAdminCredentials(onChange func()) *AdminCredentials {
	return &AdminCredentials{onChange: onChange}
}

// Run looks for changes until ctx is done.
func (a *AdminCredentials) Run(ctx context.Context) {
	ticker := time.NewTicker(credentialsInterval)
	defer ticker.Stop()

	// An error is not a change, AdminPassword reports and retries it.
	lastUsername, lastPassword, _ := adminCredentials() //nolint:errcheck // See above.

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		username, password, err := adminCredentials()
		if err != nil || (username == lastUsername && password == lastPassword) {
			continue
		}

		lastUsername, lastPassword = username, password

		a.onChange()
	}
}

// HasSynced is always true, because AdminPassword reads the credentials itself.
func (a *AdminCredentials) HasSynced() bool { return true }

// Objects returns nothing. The credentials don't come from the Kubernetes API.
func (a *AdminCredentials) Objects() []kube.Object { return nil }

// Publish changes the password if the user can't log in with it.
func (a *AdminPassword) Publish(ctx context.Context) (bool, error) {
	if a.pending == nil {
		return false, nil
	}

	id, err := a.users.UserID(ctx, a.pending.username)
	if err != nil {
		return false, fmt.Errorf("find user %q: %w", a.pending.username, err)
	}

	if !a.pending.wrong {
		ok, err := a.users.CheckPassword(ctx, a.pending.username, a.pending.password)
		if err != nil {
			return false, fmt.Errorf("check the password of user %q: %w", a.pending.username, err)
		}

		if ok {
			a.pending = nil
			return false, nil
		}

		a.pending.wrong = true
	}

	if err := a.users.SetPassword(ctx, id, a.pending.password); err != nil {
		return false, fmt.Errorf("set the password of user %q: %w", a.pending.username, err)
	}

	a.logger.Info("Password changed", "user", a.pending.username)
	a.pending = nil

	return true, nil
}

// Resync is not needed. The password is checked again after an outage of Grafana.
func (a *AdminPassword) Resync() time.Duration { return 0 }
