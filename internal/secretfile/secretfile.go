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

var (
	envReference  = regexp.MustCompile(`\$(?:__env)?\{([^}]+)\}`)
	fileReference = regexp.MustCompile(`\$__file\{([^}]*)\}`)
)

// Expand replaces ${name}, $__env{name} and $__file{path} like the configuration
// of Grafana does. Grafana uses an empty value for a variable that is not set.
// That is an error here, because the variable may only be missing in the
// container of the sidecar.
func Expand(s string) (string, error) {
	var errs []error

	replace := func(pattern *regexp.Regexp, lookup func(string) (string, error)) {
		s = pattern.ReplaceAllStringFunc(s, func(match string) string {
			value, err := lookup(pattern.FindStringSubmatch(match)[1])
			if err != nil {
				errs = append(errs, err)
			}

			return value
		})
	}

	// The same order as in Grafana, so a variable can refer to a file.
	replace(envReference, expandEnv)
	replace(fileReference, expandFile)

	return s, errors.Join(errs...)
}

func expandEnv(name string) (string, error) {
	value, ok := os.LookupEnv(name)

	switch {
	case name == "HOSTNAME" && value == "":
		return os.Hostname()
	case !ok:
		return "", fmt.Errorf("environment variable %s is not set", name)
	default:
		return value, nil
	}
}

func expandFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("$__file{} needs a path")
	}

	return Lookup(path, "")
}
