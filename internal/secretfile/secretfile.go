// Package secretfile looks up credentials.
package secretfile

import (
	"fmt"
	"os"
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
