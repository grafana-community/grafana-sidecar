// Package secretfile looks up credentials.
package secretfile

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Lookup returns the trimmed content of the file, or the environment variable
// if no file is configured. Files are read every time, because mounted
// credentials can be rotated.
func Lookup(path, env string) (string, error) {
	if path == "" {
		return os.Getenv(env), nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read credentials: %w", err)
	}

	return strings.TrimSpace(string(raw)), nil
}

var reference = regexp.MustCompile(`\$__(file|env)\{([^}]*)\}`)

// Expand replaces $__file{path} and $__env{name} like the configuration of
// Grafana does.
func Expand(s string) (string, error) {
	var errs []error

	s = reference.ReplaceAllStringFunc(s, func(match string) string {
		parts := reference.FindStringSubmatch(match)

		if parts[1] == "env" {
			value, ok := os.LookupEnv(parts[2])
			if !ok {
				errs = append(errs, fmt.Errorf("environment variable %s is not set", parts[2]))
			}

			return value
		}

		value, err := Lookup(parts[2], "")
		if parts[2] == "" {
			err = errors.New("$__file{} needs a path")
		}

		if err != nil {
			errs = append(errs, err)
		}

		return value
	})

	return s, errors.Join(errs...)
}
