package provision

import (
	"context"
	"errors"

	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

// objectCache remembers what was made of the content of every object, so that
// only changed objects have to be read again.
type objectCache[T any] map[string]cached[T]

type cached[T any] struct {
	version string
	value   T
}

// update returns the results of read in the order of objects. After an error,
// nothing is known about at least one object, so the results must not be used
// to delete something. It then returns none at all.
func (c *objectCache[T]) update(
	ctx context.Context, objects []kube.Object, read func(obj *kube.Object, content kube.Content) T,
) ([]T, error) {
	next, results := make(objectCache[T], len(objects)), make([]T, 0, len(objects))

	for i := range objects {
		obj := &objects[i]

		entry, ok := (*c)[obj.String()]
		if !ok || obj.ResourceVersion == "" || entry.version != obj.ResourceVersion {
			content, err := obj.Load(ctx)
			if errors.Is(err, kube.ErrGone) {
				continue
			}

			if err != nil {
				return nil, err
			}

			entry = cached[T]{version: obj.ResourceVersion, value: read(obj, content)}

			// The next attempt continues here after an error.
			if *c == nil {
				*c = objectCache[T]{}
			}

			(*c)[obj.String()] = entry
		}

		next[obj.String()] = entry
		results = append(results, entry.value)
	}

	*c = next

	return results, nil
}

// objectReader reads the content of objects again. It keeps the last one,
// because an object can have many keys.
type objectReader struct {
	object  string
	content kube.Content
}

func (r *objectReader) read(ctx context.Context, obj *kube.Object, key string) ([]byte, error) {
	if r.object != obj.String() {
		content, err := obj.Load(ctx)
		if err != nil {
			return nil, err
		}

		r.object, r.content = obj.String(), content
	}

	return r.content.Bytes(key)
}
