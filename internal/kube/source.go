package kube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

const pageSize = 500

// ErrGone means that an object was deleted in the meantime.
var ErrGone = errors.New("the resource was deleted")

// Object is a ConfigMap or Secret without its content.
type Object struct {
	Kind            config.Resource
	Namespace       string
	Name            string
	UID             types.UID
	ResourceVersion string
	Created         time.Time
	Annotations     map[string]string
	// Load reads the content, which can be newer than ResourceVersion. There is
	// another change then. It returns ErrGone if the object doesn't exist.
	Load func(ctx context.Context) (Content, error)
}

// Content is the data of a ConfigMap or Secret.
type Content struct {
	Text   map[string]string
	Binary map[string][]byte
}

func (o *Object) String() string {
	return fmt.Sprintf("%s/%s/%s", o.Namespace, o.Kind, o.Name)
}

// Keys returns all keys in alphabetical order.
func (c Content) Keys() []string {
	return slices.Sorted(func(yield func(string) bool) {
		for key := range c.Text {
			if !yield(key) {
				return
			}
		}

		for key := range c.Binary {
			if !yield(key) {
				return
			}
		}
	})
}

// Bytes returns the value of a key, or ErrGone if it doesn't exist.
func (c Content) Bytes(key string) ([]byte, error) {
	if text, ok := c.Text[key]; ok {
		return []byte(text), nil
	}

	if data, ok := c.Binary[key]; ok {
		return data, nil
	}

	return nil, ErrGone
}

// Compare orders objects by age. It decides which object wins a conflict, so
// that a new object can't take over what an existing one provides.
func Compare(a, b Object) int {
	return cmp.Or(
		a.Created.Compare(b.Created),
		cmp.Compare(a.Namespace, b.Namespace),
		cmp.Compare(a.Kind, b.Kind),
		cmp.Compare(a.Name, b.Name),
	)
}

// source keeps the objects of one kind in one namespace.
type source interface {
	run(ctx context.Context)
	hasSynced() bool
	objects() []Object
}

// Sources is everything one provisioner reads from Kubernetes.
type Sources struct {
	sources []source
}

// NewSources creates the sources of a provisioner. onChange is called after
// every change and must not block, onError after every failed request.
func NewSources(
	client *Client, p *config.Provisioner, logger *slog.Logger, onChange, onError func(),
) (*Sources, error) {
	names := make([]config.Name, 0, len(p.Names))

	for _, s := range p.Names {
		name, err := config.ParseName(s)
		if err != nil {
			return nil, err
		}

		names = append(names, name)
	}

	s := &Sources{}
	unique := map[target]bool{}

	for _, ns := range p.Namespaces {
		if ns == config.AllNamespaces {
			ns = metav1.NamespaceAll
		}

		for _, kind := range p.Resource.Kinds() {
			for _, t := range targets(ns, kind, p.LabelSelector, names) {
				if unique[t] {
					continue
				}

				unique[t] = true
				log := logger.With("kind", t.kind, "namespace", cmp.Or(t.namespace, config.AllNamespaces))

				if p.Method == config.MethodPoll {
					s.sources = append(s.sources, &pollSource{
						client: client, target: t, interval: p.PollInterval.Duration,
						logger: log, onChange: onChange, onError: onError,
					})

					continue
				}

				src, err := newWatchSource(client, t, log, onChange, onError)
				if err != nil {
					return nil, err
				}

				s.sources = append(s.sources, src)
			}
		}
	}

	return s, nil
}

// target is what a single list or watch request covers. Selecting by name
// replaces the label selector, so that access can be limited with resourceNames.
type target struct {
	kind      config.Resource
	namespace string
	selector  string
	name      string
}

func targets(ns string, kind config.Resource, selector string, names []config.Name) []target {
	if len(names) == 0 {
		return []target{{kind: kind, namespace: ns, selector: selector}}
	}

	var result []target

	for _, n := range names {
		if n.Kind != "" && n.Kind != kind {
			continue
		}

		if n.Namespace != "" && ns != metav1.NamespaceAll && n.Namespace != ns {
			continue
		}

		result = append(result, target{kind: kind, namespace: cmp.Or(n.Namespace, ns), name: n.Name})
	}

	return result
}

func (t target) resource() schema.GroupVersionResource {
	if t.kind == config.ResourceSecret {
		return corev1.SchemeGroupVersion.WithResource("secrets")
	}

	return corev1.SchemeGroupVersion.WithResource("configmaps")
}

func (t target) apply(opts *metav1.ListOptions) {
	if t.name != "" {
		opts.FieldSelector = fields.OneTermEqualSelector(metav1.ObjectNameField, t.name).String()
		return
	}

	opts.LabelSelector = t.selector
}

// Run reads from Kubernetes until ctx is done.
func (s *Sources) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, src := range s.sources {
		wg.Go(func() { src.run(ctx) })
	}

	wg.Wait()
}

// HasSynced reports whether all objects have been read at least once. Until
// then Objects is incomplete and must not be used to delete anything.
func (s *Sources) HasSynced() bool {
	for _, src := range s.sources {
		if !src.hasSynced() {
			return false
		}
	}

	return true
}

// Objects returns the current objects, oldest first.
func (s *Sources) Objects() []Object {
	var result []Object
	for _, src := range s.sources {
		result = append(result, src.objects()...)
	}

	slices.SortFunc(result, Compare)

	// Names with and without a namespace can select the same object.
	return slices.CompactFunc(result, func(a, b Object) bool { return a.String() == b.String() })
}

type watchSource struct {
	client   *Client
	target   target
	informer cache.SharedIndexInformer
	// registration has synced once onChange was called for the initial objects.
	registration cache.ResourceEventHandlerRegistration
}

func newWatchSource(
	client *Client, t target, logger *slog.Logger, onChange, onError func(),
) (*watchSource, error) {
	informer := metadatainformer.NewFilteredMetadataInformer(
		client.Metadata, t.resource(), t.namespace, 0, nil, t.apply).Informer()

	// These are not needed and can be larger than the object.
	err := informer.SetTransform(func(obj any) (any, error) {
		if o, ok := obj.(metav1.Object); ok {
			o.SetManagedFields(nil)
			delete(o.GetAnnotations(), corev1.LastAppliedConfigAnnotation)
		}

		return obj, nil
	})
	if err != nil {
		return nil, fmt.Errorf("configure informer: %w", err)
	}

	// The reflector retries with a backoff on its own.
	err = informer.SetWatchErrorHandlerWithContext(func(_ context.Context, _ *cache.Reflector, err error) {
		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || errors.Is(err, io.EOF) {
			logger.Debug("Watch ended, starting a new one", "reason", err)
			return
		}

		onError()
		logger.Error("Reading from Kubernetes failed", "error", err)
	})
	if err != nil {
		return nil, fmt.Errorf("configure informer: %w", err)
	}

	registration, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { onChange() },
		UpdateFunc: func(oldObj, newObj any) {
			// A new list repeats unchanged objects.
			if resourceVersion(oldObj) != resourceVersion(newObj) {
				onChange()
			}
		},
		DeleteFunc: func(any) { onChange() },
	})
	if err != nil {
		return nil, fmt.Errorf("configure informer: %w", err)
	}

	return &watchSource{client: client, target: t, informer: informer, registration: registration}, nil
}

func resourceVersion(obj any) string {
	if o, ok := obj.(metav1.Object); ok {
		return o.GetResourceVersion()
	}

	return ""
}

func (s *watchSource) run(ctx context.Context) { s.informer.RunWithContext(ctx) }
func (s *watchSource) hasSynced() bool         { return s.registration.HasSynced() }

func (s *watchSource) objects() []Object {
	items := s.informer.GetStore().List()
	result := make([]Object, 0, len(items))

	for _, item := range items {
		if o, ok := item.(*metav1.PartialObjectMetadata); ok {
			result = append(result, newObject(s.client, s.target.kind, o))
		}
	}

	return result
}

func newObject(client *Client, kind config.Resource, o *metav1.PartialObjectMetadata) Object {
	namespace, name := o.Namespace, o.Name

	return Object{
		Kind:            kind,
		Namespace:       namespace,
		Name:            name,
		UID:             o.UID,
		ResourceVersion: o.ResourceVersion,
		Created:         o.CreationTimestamp.Time,
		Annotations:     o.Annotations,
		Load: func(ctx context.Context) (Content, error) {
			content, err := load(ctx, client.Content, kind, namespace, name)

			switch {
			case apierrors.IsNotFound(err):
				return Content{}, ErrGone
			case err != nil:
				return Content{}, fmt.Errorf("read %s/%s/%s: %w", namespace, kind, name, err)
			default:
				return content, nil
			}
		},
	}
}

func load(ctx context.Context, client kubernetes.Interface, kind config.Resource, namespace, name string) (Content, error) {
	if kind == config.ResourceSecret {
		secret, err := client.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Content{}, err
		}

		return Content{Binary: secret.Data}, nil
	}

	cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return Content{}, err
	}

	return Content{Text: cm.Data, Binary: cm.BinaryData}, nil
}

// pollSource lists periodically, for clusters where watches are not possible.
type pollSource struct {
	client   *Client
	target   target
	interval time.Duration
	logger   *slog.Logger
	onChange func()
	onError  func()

	mu     sync.Mutex
	synced bool
	items  []Object
}

func (s *pollSource) run(ctx context.Context) {
	const minRetry = time.Second

	retry := minRetry

	for ctx.Err() == nil {
		delay := s.interval

		items, err := s.list(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			s.onError()
			s.logger.Error("Reading from Kubernetes failed", "error", err)

			delay = retry
			retry = min(retry*2, s.interval)
		} else {
			retry = minRetry

			s.update(items)
		}

		select {
		case <-ctx.Done():
		case <-time.After(wait.Jitter(delay, 0.1)):
		}
	}
}

func (s *pollSource) update(items []Object) {
	versions := func(objs []Object) map[string]string {
		m := make(map[string]string, len(objs))
		for i := range objs {
			m[objs[i].String()] = objs[i].ResourceVersion
		}

		return m
	}

	s.mu.Lock()
	changed := !maps.Equal(versions(s.items), versions(items))
	s.items, s.synced = items, true
	s.mu.Unlock()

	if changed {
		s.onChange()
	}
}

func (s *pollSource) list(ctx context.Context) ([]Object, error) {
	// A get works with permissions that don't include list.
	if s.target.name != "" && s.target.namespace != metav1.NamespaceAll {
		return s.get(ctx)
	}

	var result []Object

	opts := metav1.ListOptions{Limit: pageSize}
	s.target.apply(&opts)

	for {
		list, err := s.client.Metadata.Resource(s.target.resource()).Namespace(s.target.namespace).List(ctx, opts)
		if err != nil {
			return nil, err
		}

		for i := range list.Items {
			result = append(result, newObject(s.client, s.target.kind, &list.Items[i]))
		}

		if list.Continue == "" {
			return result, nil
		}

		opts.Continue = list.Continue
	}
}

func (s *pollSource) get(ctx context.Context) ([]Object, error) {
	o, err := s.client.Metadata.Resource(s.target.resource()).Namespace(s.target.namespace).
		Get(ctx, s.target.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return []Object{newObject(s.client, s.target.kind, o)}, nil
}

func (s *pollSource) hasSynced() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.synced
}

func (s *pollSource) objects() []Object {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.items
}
