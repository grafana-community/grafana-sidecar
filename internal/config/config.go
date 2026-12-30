// Package config defines and validates the configuration file of the sidecar.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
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
	TypeAlerting      Type = "alerting"
	TypeDashboards    Type = "dashboards"
	// TypeManifests applies Grafana API objects instead of writing files.
	TypeManifests Type = "manifests"
	// TypeRepositories is TypeManifests preset for Git Sync.
	TypeRepositories Type = "repositories"
	// TypeAdminPassword sets the password of the Grafana admin.
	TypeAdminPassword Type = "admin-password"
)

// Kinds of Grafana's Git Sync.
const (
	GitSyncGroup   = "provisioning.grafana.app"
	KindConnection = "Connection"
	KindRepository = "Repository"
)

// API groups of Grafana's alerting.
const (
	AlertingNotificationsGroup = "notifications.alerting.grafana.app"
	AlertingRulesGroup         = "rules.alerting.grafana.app"
	KindRuleSequence           = "RuleSequence"
)

// alertingResources are in the order of their dependencies. Only the kinds
// that have to exist for others come from another group.
var alertingResources = []GroupKind{
	{Group: "folder.grafana.app", Kind: "Folder"},
	{Group: AlertingNotificationsGroup, Kind: "TemplateGroup"},
	{Group: AlertingNotificationsGroup, Kind: "TimeInterval"},
	{Group: AlertingNotificationsGroup, Kind: "Receiver"},
	{Group: AlertingNotificationsGroup, Kind: "InhibitionRule"},
	{Group: AlertingNotificationsGroup, Kind: "RoutingTree"},
	{Group: AlertingRulesGroup, Kind: "RecordingRule"},
	{Group: AlertingRulesGroup, Kind: "AlertRule"},
	{Group: AlertingRulesGroup, Kind: KindRuleSequence},
}

// typeOrder is the order in which provisioners are handled. It follows Grafana,
// which provisions data sources first and dashboards last at startup. A new
// password should not have to wait for any of them. Manifests can contain the
// folders of alert rules and dashboards.
var typeOrder = []Type{
	TypeAdminPassword, TypeDatasources, TypePlugins, TypeAccessControl, TypeManifests, TypeAlerting,
	TypeDashboards, TypeRepositories,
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
	TypeAlerting: {
		"grafana_alert", "/etc/grafana/provisioning/alerting", "/api/admin/provisioning/alerting/reload",
	},
	TypeDashboards: {
		"grafana_dashboard", "/tmp/dashboards", "/api/admin/provisioning/dashboards/reload",
	},
}

// Target is where dashboards and alerting resources go.
type Target string

const (
	// TargetAPI uses the API of Grafana, which has to be 13.4 or later. It is the
	// default for dashboards.
	TargetAPI Target = "api"
	// TargetFiles writes provisioning files. It is the default for alerting.
	TargetFiles Target = "files"
)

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
	// ResourceNone is for provisioners that only download dashboards, and for
	// TypeAdminPassword. They don't need access to the Kubernetes API.
	ResourceNone Resource = "none"
)

// Kinds returns the single kinds a Resource stands for.
func (r Resource) Kinds() []Resource {
	switch r {
	case ResourceBoth:
		return []Resource{ResourceConfigMap, ResourceSecret}
	case ResourceNone:
		return nil
	case ResourceConfigMap, ResourceSecret:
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
}

// Kubernetes configures the Kubernetes API client.
type Kubernetes struct {
	InsecureSkipVerify bool `json:"insecureSkipVerify"`
	// Events reports failures as Events of the affected ConfigMap or Secret.
	Events bool `json:"events"`
}

// Sync controls how changes are collected into one update of Grafana.
type Sync struct {
	// Debounce is how long no further change may arrive before syncing.
	Debounce metav1.Duration `json:"debounce"`
	// MaxDelay bounds the wait if changes keep arriving.
	MaxDelay metav1.Duration `json:"maxDelay"`
}

// Downloads configures the handling of "*.url" keys and of Provisioner.Dashboards.
type Downloads struct {
	// Enabled, UsernameFile and PasswordFile are only for "*.url" keys.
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

	// Target is only for dashboards and alerting. All other types have only one.
	Target Target `json:"target"`

	// Folder is a folder on disk, or in Grafana for TargetAPI.
	Folder             string `json:"folder"`
	FolderAnnotation   string `json:"folderAnnotation"`
	FolderPerNamespace bool   `json:"folderPerNamespace"`
	// FolderBase is removed from absolute paths. It is only for dashboards that
	// use TargetAPI, because these paths were made for files on disk.
	FolderBase string `json:"folderBase"`

	// Settings of provisioners that write files.
	AdditionalFolders []string `json:"additionalFolders"`
	UniqueFilenames   bool     `json:"uniqueFilenames"`
	FileMode          string   `json:"fileMode"`
	Reload            Reload   `json:"reload"`

	// Dashboards are only for TypeDashboards and downloaded in addition to what the resources contain.
	Dashboards []Dashboard `json:"dashboards"`

	Resources []GroupKind `json:"resources"`

	// Settings of provisioners that use the API.
	Organization   Organization     `json:"organization"`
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

// Organization selects an organization of Grafana, which has to exist. It is an
// object, so that there can be other ways to select or create one.
type Organization struct {
	// ID is 1 by default, which is the organization that always exists.
	ID int `json:"id"`
}

// Namespace returns the namespace of the organization in the API of Grafana.
func (o Organization) Namespace() string {
	if o.ID == 1 {
		return "default"
	}

	return fmt.Sprintf("org-%d", o.ID)
}

// Dashboard is a dashboard to download from grafana.com or any other URL.
type Dashboard struct {
	// Path of the file, relative to the folder of the provisioner or absolute.
	// With TargetAPI, only the folder in it matters.
	Path       string      `json:"path"`
	GrafanaCom *GrafanaCom `json:"grafanaCom"`
	// URL and the values of Headers can contain $__file{path} and $__env{name}.
	URL     string   `json:"url"`
	Headers []Header `json:"headers"`
	// Base64 means that the response is encoded.
	Base64 bool `json:"base64"`

	// Title replaces the title of the dashboard.
	Title string `json:"title"`
	// Datasource replaces all data sources that are given by name.
	Datasource string `json:"datasource"`
	// Inputs are the values of placeholders such as ${DS_PROMETHEUS}.
	Inputs map[string]string `json:"inputs"`
}

// GrafanaCom identifies a dashboard on grafana.com.
type GrafanaCom struct {
	ID       int `json:"id"`
	Revision int `json:"revision"`
}

// Header is an HTTP request header.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// GroupKind is a kind of Grafana API object a provisioner may manage.
type GroupKind struct {
	Group string `json:"group"`
	Kind  string `json:"kind"`
}

// WritesFiles reports whether the provisioner writes files instead of calling the API.
func (p *Provisioner) WritesFiles() bool {
	_, ok := fileTypes[p.Type]
	return ok && p.Target != TargetAPI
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

	if p.Type == TypeAdminPassword {
		setDefault(&p.Resource, ResourceNone)
		return
	}

	setDefault(&p.Method, MethodWatch)
	setDefault(&p.PollInterval.Duration, time.Minute)

	if len(p.Namespaces) == 0 && podNamespace != "" {
		p.Namespaces = []string{podNamespace}
	}

	if p.Type == TypeDashboards {
		setDefault(&p.Target, TargetAPI)
		setDefault(&p.FolderAnnotation, DefaultFolderAnnotation)

		if p.Target == TargetAPI {
			setDefault(&p.FolderBase, fileTypes[TypeDashboards].folder)
		}
	}

	if p.Type == TypeAlerting {
		setDefault(&p.Target, TargetFiles)

		if p.Target == TargetAPI && len(p.Resources) == 0 {
			p.Resources = slices.Clone(alertingResources)
		}
	}

	defaults := fileTypes[p.Type]
	setDefault(&p.LabelSelector, defaults.label)

	if p.WritesFiles() {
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

	setDefault(&p.Organization.ID, 1)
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

	// In a fixed order, so that the same mistakes always lead to the same error.
	for _, d := range []struct {
		name  string
		value time.Duration
	}{
		{"grafana.timeout", c.Grafana.Timeout.Duration},
		{"sync.debounce", c.Sync.Debounce.Duration},
		{"sync.maxDelay", c.Sync.MaxDelay.Duration},
		{"downloads.timeout", c.Downloads.Timeout.Duration},
		{"downloads.refreshInterval", c.Downloads.RefreshInterval.Duration},
	} {
		if d.value < 0 {
			errs = append(errs, fmt.Errorf("%s must not be negative", d.name))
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

		for j := range c.Provisioners {
			if p.ownsNamesOf(&c.Provisioners[j]) {
				errs = append(errs, fmt.Errorf("provisioners[%d]: name %q must not start with %q, because provisioner %q "+
					"would delete its notification objects", j, c.Provisioners[j].Name, p.NamePrefix(), p.Name))
			}
		}
	}

	return errors.Join(errs...)
}

// NamePrefix is how the names of notification objects start that belong to the
// provisioner. Grafana doesn't store any other hint.
func (p *Provisioner) NamePrefix() string { return p.Name + "-" }

// ownsNamesOf reports whether objects of other look like those of p.
func (p *Provisioner) ownsNamesOf(other *Provisioner) bool {
	return p.hasNotifications() && other.hasNotifications() && p.Organization == other.Organization &&
		strings.HasPrefix(other.Name, p.NamePrefix())
}

func (p *Provisioner) hasNotifications() bool {
	return slices.ContainsFunc(p.Resources, func(r GroupKind) bool { return r.Group == AlertingNotificationsGroup })
}

func (p *Provisioner) validate() []error {
	var errs []error

	if !slices.Contains(typeOrder, p.Type) {
		return []error{fmt.Errorf("unknown type %q, expected one of %v", p.Type, typeOrder)}
	}

	if msgs := validation.IsDNS1123Label(p.Name); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("invalid name: %s", strings.Join(msgs, ", ")))
	}

	if p.Type == TypeAdminPassword {
		// It has the same settings as Grafana, which are environment variables.
		if !reflect.DeepEqual(*p, Provisioner{Name: p.Name, Type: p.Type, Resource: ResourceNone}) {
			errs = append(errs, fmt.Errorf("type %s has no settings except name", p.Type))
		}

		return errs
	}

	if _, err := labels.Parse(p.LabelSelector); err != nil {
		errs = append(errs, fmt.Errorf("invalid labelSelector: %w", err))
	}

	if !slices.Contains([]Resource{ResourceConfigMap, ResourceSecret, ResourceBoth, ResourceNone}, p.Resource) {
		errs = append(errs, fmt.Errorf("unknown resource %q, expected configmap, secret, both or none", p.Resource))
	}

	if p.Resource == ResourceNone && len(p.Dashboards) == 0 {
		errs = append(errs, errors.New("resource none needs a list of dashboards"))
	}

	if p.Method != MethodWatch && p.Method != MethodPoll {
		errs = append(errs, fmt.Errorf("unknown method %q, expected watch or poll", p.Method))
	}

	if p.PollInterval.Duration < time.Second {
		errs = append(errs, errors.New("pollInterval must be at least 1s"))
	}

	errs = append(errs, p.validateSelection()...)

	if (p.Type == TypeDashboards || p.Type == TypeAlerting) != (p.Target != "") || (p.Target != "" && p.Target != TargetAPI && p.Target != TargetFiles) {
		errs = append(errs, fmt.Errorf("target %q is not supported for type %s", p.Target, p.Type))
	}

	if len(p.Dashboards) > 0 {
		errs = append(errs, p.validateDashboards()...)
	}

	if p.WritesFiles() {
		return append(errs, p.validateFiles()...)
	}

	errs = append(errs, p.validateAPI()...)

	if p.Type == TypeDashboards {
		return errs
	}

	return append(errs, p.validateManifests()...)
}

// validateSelection checks which namespaces and names are read.
func (p *Provisioner) validateSelection() []error {
	var errs []error

	if len(p.Namespaces) == 0 && p.Resource != ResourceNone {
		errs = append(errs, errors.New("namespaces is empty and the namespace of the pod is unknown"))
	}

	if slices.Contains(p.Namespaces, "") {
		errs = append(errs, errors.New("namespaces must not contain an empty name"))
	}

	if slices.Contains(p.Namespaces, AllNamespaces) && len(p.Namespaces) > 1 {
		errs = append(errs, fmt.Errorf("namespaces must not combine %s with other namespaces", AllNamespaces))
	}

	for _, s := range p.Names {
		name, err := ParseName(s)

		switch {
		case err != nil:
			errs = append(errs, err)
		case name.Kind != "" && !slices.Contains(p.Resource.Kinds(), name.Kind):
			errs = append(errs, fmt.Errorf("names: %q is excluded by resource %s", s, p.Resource))
		case name.Namespace != "" && !slices.Contains(p.Namespaces, name.Namespace) &&
			!slices.Contains(p.Namespaces, AllNamespaces):
			errs = append(errs, fmt.Errorf("names: %q is not in one of the namespaces %v", s, p.Namespaces))
		}
	}

	return errs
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

	if !strings.HasPrefix(p.Reload.Path, "/") {
		errs = append(errs, fmt.Errorf("reload.path %q must start with /", p.Reload.Path))
	}

	if p.FolderBase != "" {
		errs = append(errs, errors.New("folderBase is only supported for dashboards with target: api"))
	}

	if p.Organization != (Organization{}) {
		errs = append(errs, errors.New("organization is only supported with the API, use the orgId in the files instead"))
	}

	if len(p.Resources) > 0 || p.Prune != nil || p.ResyncInterval != nil {
		errs = append(errs, fmt.Errorf("resources, prune and resyncInterval are not supported for type %s", p.Type))
	}

	return errs
}

func (p *Provisioner) validateDashboards() []error {
	if p.Type != TypeDashboards {
		return []error{fmt.Errorf("dashboards are not supported for type %s", p.Type)}
	}

	var errs []error

	paths := map[string]bool{}

	for i := range p.Dashboards {
		d := &p.Dashboards[i]

		path := d.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(p.Folder, path)
		}

		if path = filepath.Clean(path); paths[path] {
			errs = append(errs, fmt.Errorf("dashboards[%d]: path %q is used twice", i, d.Path))
		}

		paths[path] = true

		if err := d.validate(); err != nil {
			errs = append(errs, fmt.Errorf("dashboards[%d] (%s): %w", i, d.Path, err))
		}
	}

	return errs
}

func (d *Dashboard) validate() error {
	var errs []error

	if filepath.Ext(d.Path) != ".json" {
		// Grafana ignores other files.
		errs = append(errs, errors.New("path must end in .json"))
	}

	switch {
	case (d.GrafanaCom == nil) == (d.URL == ""):
		errs = append(errs, errors.New("exactly one of grafanaCom and url is required"))
	case d.GrafanaCom != nil && (d.GrafanaCom.ID <= 0 || d.GrafanaCom.Revision <= 0):
		errs = append(errs, errors.New("grafanaCom needs an id and a revision"))
	case d.GrafanaCom != nil && len(d.Headers) > 0:
		errs = append(errs, errors.New("headers are only supported together with url"))
	}

	for _, h := range d.Headers {
		if h.Name == "" || strings.ContainsAny(h.Name, ": ") {
			errs = append(errs, fmt.Errorf("invalid header name %q", h.Name))
		}
	}

	return errors.Join(errs...)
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

	if p.Folder != "" || p.FolderAnnotation != "" || p.FolderPerNamespace || p.FolderBase != "" {
		errs = append(errs, fmt.Errorf("folder settings are not supported for type %s", p.Type))
	}

	return errs
}

// validateAPI checks what all provisioners that use the API have in common.
func (p *Provisioner) validateAPI() []error {
	var errs []error

	if p.Organization.ID < 1 {
		errs = append(errs, errors.New("organization.id must be positive"))
	}

	if p.ResyncInterval.Duration < 0 {
		errs = append(errs, errors.New("resyncInterval must not be negative"))
	}

	if len(p.AdditionalFolders) > 0 || p.UniqueFilenames || p.FileMode != "" || p.Reload != (Reload{}) {
		errs = append(errs, errors.New("file settings are only supported for provisioners that write files"))
	}

	if p.Type == TypeDashboards && !filepath.IsAbs(p.FolderBase) {
		errs = append(errs, fmt.Errorf("folderBase %q must be an absolute path", p.FolderBase))
	}

	if p.Type == TypeDashboards && len(p.Resources) > 0 {
		errs = append(errs, fmt.Errorf("resources are not supported for type %s", p.Type))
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
