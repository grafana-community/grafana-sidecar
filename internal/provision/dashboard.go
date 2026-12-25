package provision

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/download"
)

var errNotJSON = errors.New("content is not a JSON object")

const grafanaComURL = "https://grafana.com/api/dashboards/%d/revisions/%d/download"

// dashboardRequest describes how to download a dashboard of the configuration.
func dashboardRequest(d *config.Dashboard) download.Request {
	req := download.Request{
		URL:     d.URL,
		Headers: map[string]string{"Accept": "application/json"},
		Convert: func(raw []byte) ([]byte, error) { return convertDashboard(d, raw) },
	}

	if d.GrafanaCom != nil {
		req.URL = fmt.Sprintf(grafanaComURL, d.GrafanaCom.ID, d.GrafanaCom.Revision)
		// A published revision never changes.
		req.Immutable = true
	}

	for _, h := range d.Headers {
		req.Headers[h.Name] = h.Value
	}

	return req
}

// convertDashboard checks that raw is a dashboard and applies the changes from
// the configuration. Without changes, the original formatting is kept.
func convertDashboard(d *config.Dashboard, raw []byte) ([]byte, error) {
	if d.Base64 {
		decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(raw)))
		if err != nil {
			return nil, errors.New("content is not valid base64")
		}

		raw = decoded
	}

	raw, err := decompress(raw)
	if err != nil {
		return nil, err
	}

	// Numbers must not lose precision.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	var dashboard map[string]any
	if err := decoder.Decode(&dashboard); err != nil || dashboard == nil {
		return nil, errNotJSON
	}

	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("content is not a single JSON object")
	}

	if d.Title == "" && d.Datasource == "" && len(d.Inputs) == 0 {
		return raw, nil
	}

	replaceInputs := inputReplacer(d.Inputs)
	walk(dashboard, func(key string, value any) any {
		if s, ok := value.(string); ok {
			value = replaceInputs(s)
		}

		if key == "datasource" && d.Datasource != "" && isDatasourceName(value) {
			return d.Datasource
		}

		return value
	})

	if d.Title != "" {
		spec := dashboard
		if isDashboardObject(dashboard) {
			spec, _ = dashboard["spec"].(map[string]any) //nolint:errcheck // Checked before.
		}

		spec["title"] = d.Title
	}

	var out bytes.Buffer

	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")

	if err := encoder.Encode(dashboard); err != nil {
		return nil, fmt.Errorf("encode dashboard: %w", err)
	}

	return out.Bytes(), nil
}

// isDatasourceName reports whether value refers to a data source by its name,
// or to the default one. Newer dashboards use objects with a type and a UID.
// Names such as "-- Mixed --" are built into Grafana.
func isDatasourceName(value any) bool {
	if value == nil {
		return true
	}

	name, ok := value.(string)

	return ok && (!strings.HasPrefix(name, "-- ") || !strings.HasSuffix(name, " --"))
}

var inputPattern = regexp.MustCompile(`\$\{\w+\}|\$\w+`)

// inputReplacer replaces ${NAME} and $NAME.
func inputReplacer(inputs map[string]string) func(string) string {
	return func(s string) string {
		return inputPattern.ReplaceAllStringFunc(s, func(match string) string {
			if value, ok := inputs[strings.Trim(match, "${}")]; ok {
				return value
			}

			return match
		})
	}
}

// walk replaces every value that is not an object or a list with the result of
// fn. Elements of a list have the key "".
func walk(node any, fn func(key string, value any) any) {
	visit := func(key string, child any) any {
		switch child.(type) {
		case map[string]any, []any:
			walk(child, fn)
			return child
		default:
			return fn(key, child)
		}
	}

	switch node := node.(type) {
	case map[string]any:
		for key, child := range node {
			node[key] = visit(key, child)
		}
	case []any:
		for i, child := range node {
			node[i] = visit("", child)
		}
	}
}
