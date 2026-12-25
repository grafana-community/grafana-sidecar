// Package config defines and validates the configuration file of the sidecar.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

// AllNamespaces selects resources from every namespace.
const AllNamespaces = "ALL"

// DefaultFolderAnnotation is the annotation k8s-sidecar uses by default.
const DefaultFolderAnnotation = "k8s-sidecar-target-directory"

// Type selects what a provisioner manages in Grafana.
type Type string

const (
	TypeDatasources   Type = "datasources"
	TypePlugins       Type = "plugins"
	TypeAccessControl Type = "access-control"
	TypeNotifiers     Type = "notifiers"
	TypeAlerting      Type = "alerting"
	TypeDashboards    Type = "dashboards"
	// TypeManifests applies Grafana API objects instead of writing files.
	TypeManifests Type = "manifests"
	// TypeRepositories is TypeManifests preset for Git Sync.
	TypeRepositories Type = "repositories"
)

// Kinds of Grafana's Git Sync.
const (
	GitSyncGroup   = "provisioning.grafana.app"
	KindConnection = "Connection"
	KindRepository = "Repository"
)

// typeOrder is the order in which provisioners are handled. It follows Grafana,
// which provisions data sources first and dashboards last at startup.
var typeOrder = []Type{
	TypeDatasources, TypePlugins, TypeAccessControl, TypeNotifiers, TypeAlerting, TypeDashboards,
	TypeManifests, TypeRepositories,
}

type fileDefaults struct {
	label, folder, reloadPath string
}

var fileTypes = map[Type]fileDefaults{
	TypeDatasources: {
		"grafana_datasource", "/etc/grafana/provisioning/datasources", "/api/admin/provisioning/datasources/reload",
	},
	TypePlugins: {
		"grafana_plugin", "/etc/grafana/provisioning/plugins", "/api/admin/provisioning/plugins/reload",
	},
	TypeAccessControl: {
		"grafana_access_control", "/etc/grafana/provisioning/access-control", "/api/admin/provisioning/access-control/reload",
	},
	TypeNotifiers: {
		"grafana_notifier", "/etc/grafana/provisioning/notifiers", "/api/admin/provisioning/notifications/reload",
	},
	TypeAlerting: {
		"grafana_alert", "/etc/grafana/provisioning/alerting", "/api/admin/provisioning/alerting/reload",
	},
	TypeDashboards: {
		"grafana_dashboard", "/tmp/dashboards", "/api/admin/provisioning/dashboards/reload",
	},
}

// Method is how changes in Kubernetes are detected.
type Method string

const (
	MethodWatch Method = "watch"
	MethodPoll  Method = "poll"
)

// Resource is the kind of Kubernetes resources to read.
type Resource string

const (
	ResourceConfigMap Resource = "configmap"
	ResourceSecret    Resource = "secret"
	ResourceBoth      Resource = "both"
)

// Kinds returns the single kinds a Resource stands for.
func (r Resource) Kinds() []Resource {
	if r == ResourceBoth {
		return []Resource{ResourceConfigMap, ResourceSecret}
	}

	return []Resource{r}
}

// Config is the root of the configuration file.
type Config struct {
	Grafana      Grafana       `json:"grafana"`
	Kubernetes   Kubernetes    `json:"kubernetes"`
	Sync         Sync          `json:"sync"`
	Downloads    Downloads     `json:"downloads"`
	Provisioners []Provisioner `json:"provisioners"`
}

// Grafana describes how to reach the Grafana API. Credentials are read from
// files, or from the environment if no file is configured.
type Grafana struct {
	URL                string          `json:"url"`
	UsernameFile       string          `json:"usernameFile"`
	PasswordFile       string          `json:"passwordFile"`
	TokenFile          string          `json:"tokenFile"`
	TokenHeader        string          `json:"tokenHeader"`
	CAFile             string          `json:"caFile"`
	InsecureSkipVerify bool            `json:"insecureSkipVerify"`
	Timeout            metav1.Duration `json:"timeout"`
	// Namespace is the Grafana API namespace manifests are applied to:
	// "default" for organization 1, "org-<id>" for the others.
	Namespace string `json:"namespace"`
}

// Kubernetes configures the Kubernetes API client.
type Kubernetes struct {
	InsecureSkipVerify bool `json:"insecureSkipVerify"`
}

// Sync controls how changes are collected into one update of Grafana.
type Sync struct {
	// Debounce is how long no further change may arrive before syncing.
	Debounce metav1.Duration `json:"debounce"`
	// MaxDelay bounds the wait if changes keep arriving.
	MaxDelay metav1.Duration `json:"maxDelay"`
}

// Downloads configures the handling of "*.url" keys.
type Downloads struct {
	Enabled            *bool            `json:"enabled"`
	Timeout            metav1.Duration  `json:"timeout"`
	RefreshInterval    *metav1.Duration `json:"refreshInterval"`
	UsernameFile       string           `json:"usernameFile"`
	PasswordFile       string           `json:"passwordFile"`
	InsecureSkipVerify bool             `json:"insecureSkipVerify"`
}

// Provisioner connects a set of ConfigMaps and Secrets to one part of Grafana.
type Provisioner struct {
	Name string `json:"name"`
	Type Type   `json:"type"`

	LabelSelector string          `json:"labelSelector"`
	Resource      Resource        `json:"resource"`
	Namespaces    []string        `json:"namespaces"`
	Names         []string        `json:"names"`
	Method        Method          `json:"method"`
	PollInterval  metav1.Duration `json:"pollInterval"`

	// Settings of provisioners that write files.
	Folder             string   `json:"folder"`
	AdditionalFolders  []string `json:"additionalFolders"`
	FolderAnnotation   string   `json:"folderAnnotation"`
	FolderPerNamespace bool     `json:"folderPerNamespace"`
	UniqueFilenames    bool     `json:"uniqueFilenames"`
	FileMode           string   `json:"fileMode"`
	Script             string   `json:"script"`
	Reload             Reload   `json:"reload"`

	// Settings of provisioners that apply manifests.
	Resources      []GroupKind      `json:"resources"`
	Prune          *bool            `json:"prune"`
	ResyncInterval *metav1.Duration `json:"resyncInterval"`
}

// Reload configures the request that makes Grafana read the files again.
type Reload struct {
	Enabled *bool `json:"enabled"`
	// Initial can be set to false if Grafana starts after the first sync and
	// therefore reads the files anyway.
	Initial *bool  `json:"initial"`
	Path    string `json:"path"`
}

// GroupKind is a kind of Grafana API object a provisioner may manage.
type GroupKind struct {
	Group string `json:"group"`
	Kind  string `json:"kind"`
}

// WritesFiles reports whether the provisioner writes files instead of calling the API.
func (p *Provisioner) WritesFiles() bool {
	_, ok := fileTypes[p.Type]
	return ok
}

// Mode returns the parsed FileMode.
func (p *Provisioner) Mode() (os.FileMode, error) {
	mode, err := strconv.ParseUint(p.FileMode, 8, 32)
	if err != nil || mode > 0o777 {
		return 0, fmt.Errorf("fileMode %q is not an octal file mode such as \"0644\"", p.FileMode)
	}

	return os.FileMode(mode), nil
}

// Load reads, defaults and validates the configuration file. podNamespace
// replaces an empty list of namespaces.
func Load(path, podNamespace string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read configuration: %w", err)
	}

	return Parse(raw, podNamespace)
}

// Parse is Load for content that is already in memory.
func Parse(raw []byte, podNamespace string) (*Config, error) {
	cfg := &Config{}
	if err := yaml.UnmarshalStrict(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse configuration: %w", err)
	}

	cfg.setDefaults(podNamespace)

	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	slices.SortStableFunc(cfg.Provisioners, func(a, b Provisioner) int {
		return slices.Index(typeOrder, a.Type) - slices.Index(typeOrder, b.Type)
	})

	return cfg, nil
}

func setDefault[T comparable](value *T, def T) {
	var zero T
	if *value == zero {
		*value = def
	}
}

func (c *Config) setDefaults(podNamespace string) {
	setDefault(&c.Grafana.URL, "http://localhost:3000")
	setDefault(&c.Grafana.TokenHeader, "Authorization")
	setDefault(&c.Grafana.Timeout.Duration, time.Minute)
	setDefault(&c.Grafana.Namespace, "default")
	setDefault(&c.Sync.Debounce.Duration, time.Second)
	setDefault(&c.Sync.MaxDelay.Duration, 10*time.Second)
	setDefault(&c.Downloads.Timeout.Duration, 10*time.Second)

	if c.Downloads.Enabled == nil {
		c.Downloads.Enabled = new(true)
	}

	if c.Downloads.RefreshInterval == nil {
		c.Downloads.RefreshInterval = &metav1.Duration{Duration: 5 * time.Minute}
	}

	for i := range c.Provisioners {
		c.Provisioners[i].setDefaults(podNamespace)
	}
}

func (p *Provisioner) setDefaults(podNamespace string) {
	setDefault(&p.Name, string(p.Type))
	setDefault(&p.Method, MethodWatch)
	setDefault(&p.PollInterval.Duration, time.Minute)

	if len(p.Namespaces) == 0 && podNamespace != "" {
		p.Namespaces = []string{podNamespace}
	}

	if defaults, ok := fileTypes[p.Type]; ok {
		setDefault(&p.LabelSelector, defaults.label)
		setDefault(&p.Folder, defaults.folder)
		setDefault(&p.Reload.Path, defaults.reloadPath)
		setDefault(&p.Resource, ResourceBoth)
		setDefault(&p.FolderAnnotation, DefaultFolderAnnotation)
		setDefault(&p.FileMode, "0644")

		if p.Reload.Enabled == nil {
			p.Reload.Enabled = new(true)
		}

		if p.Reload.Initial == nil {
			p.Reload.Initial = new(true)
		}

		return
	}

	if p.Type == TypeRepositories {
		setDefault(&p.LabelSelector, "grafana_repository")
		// Repository manifests usually contain tokens.
		setDefault(&p.Resource, ResourceSecret)

		if len(p.Resources) == 0 {
			// Repositories can reference connections.
			p.Resources = []GroupKind{
				{Group: GitSyncGroup, Kind: KindConnection},
				{Group: GitSyncGroup, Kind: KindRepository},
			}
		}
	}

	setDefault(&p.LabelSelector, "grafana_manifest")
	setDefault(&p.Resource, ResourceBoth)

	if p.Prune == nil {
		p.Prune = new(true)
	}

	if p.ResyncInterval == nil {
		p.ResyncInterval = &metav1.Duration{Duration: 10 * time.Minute}
	}
}

func (c *Config) validate() error {
	var errs []error

	if u, err := url.Parse(c.Grafana.URL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		errs = append(errs, errors.New("grafana.url must be an http or https URL"))
	} else if u.User != nil {
		errs = append(errs, errors.New("grafana.url must not contain credentials"))
	}

	for name, d := range map[string]time.Duration{
		"grafana.timeout":           c.Grafana.Timeout.Duration,
		"sync.debounce":             c.Sync.Debounce.Duration,
		"sync.maxDelay":             c.Sync.MaxDelay.Duration,
		"downloads.timeout":         c.Downloads.Timeout.Duration,
		"downloads.refreshInterval": c.Downloads.RefreshInterval.Duration,
	} {
		if d < 0 {
			errs = append(errs, fmt.Errorf("%s must not be negative", name))
		}
	}

	if len(c.Provisioners) == 0 {
		errs = append(errs, errors.New("provisioners must not be empty"))
	}

	names, folders := map[string]bool{}, map[string]string{}

	for i := range c.Provisioners {
		p := &c.Provisioners[i]

		if names[p.Name] {
			errs = append(errs, fmt.Errorf("provisioners[%d]: name %q is used twice", i, p.Name))
		}

		names[p.Name] = true

		if p.WritesFiles() {
			folder := filepath.Clean(p.Folder)
			if other, ok := folders[folder]; ok {
				errs = append(errs, fmt.Errorf("provisioners[%d]: folder %s is already used by %q", i, folder, other))
			}

			folders[folder] = p.Name
		}

		for _, err := range p.validate() {
			errs = append(errs, fmt.Errorf("provisioners[%d] (%s): %w", i, p.Name, err))
		}
	}

	return errors.Join(errs...)
}

func (p *Provisioner) validate() []error {
	var errs []error

	if !slices.Contains(typeOrder, p.Type) {
		return []error{fmt.Errorf("unknown type %q, expected one of %v", p.Type, typeOrder)}
	}

	if msgs := validation.IsDNS1123Label(p.Name); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("invalid name: %s", strings.Join(msgs, ", ")))
	}

	if _, err := labels.Parse(p.LabelSelector); err != nil {
		errs = append(errs, fmt.Errorf("invalid labelSelector: %w", err))
	}

	if !slices.Contains([]Resource{ResourceConfigMap, ResourceSecret, ResourceBoth}, p.Resource) {
		errs = append(errs, fmt.Errorf("unknown resource %q, expected configmap, secret or both", p.Resource))
	}

	if p.Method != MethodWatch && p.Method != MethodPoll {
		errs = append(errs, fmt.Errorf("unknown method %q, expected watch or poll", p.Method))
	}

	if p.PollInterval.Duration < time.Second {
		errs = append(errs, errors.New("pollInterval must be at least 1s"))
	}

	if len(p.Namespaces) == 0 {
		errs = append(errs, errors.New("namespaces is empty and the namespace of the pod is unknown"))
	}

	if slices.Contains(p.Namespaces, "") {
		errs = append(errs, errors.New("namespaces must not contain an empty name"))
	}

	if slices.Contains(p.Namespaces, AllNamespaces) && len(p.Namespaces) > 1 {
		errs = append(errs, fmt.Errorf("namespaces must not combine %s with other namespaces", AllNamespaces))
	}

	for _, name := range p.Names {
		if _, err := ParseName(name); err != nil {
			errs = append(errs, err)
		}
	}

	if p.WritesFiles() {
		return append(errs, p.validateFiles()...)
	}

	return append(errs, p.validateManifests()...)
}

func (p *Provisioner) validateFiles() []error {
	var errs []error

	for _, folder := range append([]string{p.Folder}, p.AdditionalFolders...) {
		if !filepath.IsAbs(folder) || filepath.Clean(folder) == "/" {
			errs = append(errs, fmt.Errorf("folder %q must be an absolute path below /", folder))
		}
	}

	if _, err := p.Mode(); err != nil {
		errs = append(errs, err)
	}

	if p.Script != "" && !filepath.IsAbs(p.Script) {
		errs = append(errs, fmt.Errorf("script %q must be an absolute path", p.Script))
	}

	if !strings.HasPrefix(p.Reload.Path, "/") {
		errs = append(errs, fmt.Errorf("reload.path %q must start with /", p.Reload.Path))
	}

	if len(p.Resources) > 0 || p.Prune != nil || p.ResyncInterval != nil {
		errs = append(errs, fmt.Errorf("resources, prune and resyncInterval are not supported for type %s", p.Type))
	}

	return errs
}

func (p *Provisioner) validateManifests() []error {
	var errs []error

	if len(p.Resources) == 0 {
		errs = append(errs, errors.New("resources must list the group and kind of the objects to manage"))
	}

	for _, r := range p.Resources {
		if r.Group == "" || r.Kind == "" {
			errs = append(errs, errors.New("resources entries need a group and a kind"))
		}
	}

	if p.ResyncInterval.Duration < 0 {
		errs = append(errs, errors.New("resyncInterval must not be negative"))
	}

	if p.Folder != "" || len(p.AdditionalFolders) > 0 || p.FolderAnnotation != "" || p.FolderPerNamespace ||
		p.UniqueFilenames || p.FileMode != "" || p.Script != "" || p.Reload != (Reload{}) {
		errs = append(errs, fmt.Errorf("file settings are not supported for type %s", p.Type))
	}

	return errs
}

// Name is a parsed entry of Provisioner.Names. Namespace and Kind are optional.
type Name struct {
	Namespace string
	Kind      Resource
	Name      string
}

// ParseName parses "name", "kind/name" or "namespace/kind/name".
func ParseName(s string) (Name, error) {
	parts := strings.Split(s, "/")
	n := Name{Name: parts[len(parts)-1]}

	if len(parts) >= 2 {
		n.Kind = Resource(parts[len(parts)-2])
	}

	if len(parts) == 3 {
		n.Namespace = parts[0]
	}

	if len(parts) > 3 || n.Name == "" || slices.Contains(parts, "") ||
		(n.Kind != "" && n.Kind != ResourceConfigMap && n.Kind != ResourceSecret) {
		return Name{}, fmt.Errorf("invalid resource name %q, expected [[namespace/]configmap|secret/]name", s)
	}

	return n, nil
}
