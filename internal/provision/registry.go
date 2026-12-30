package provision

import "k8s.io/apimachinery/pkg/runtime/schema"

// Registry has what all provisioners want to have in Grafana, so that they don't
// work against each other. It is only used by the loop of the engine.
type Registry struct{ claims []*claims }

// claims is what one provisioner wants.
type claims struct {
	registry    *Registry
	provisioner string
	namespace   string

	objects map[claim]bool
	// folders has the folders that are defined by manifests.
	folders map[folderKey]bool
}

type claim struct {
	kind schema.GroupKind
	name string
}

// add registers a provisioner. The first one has priority.
func (r *Registry) add(provisioner, namespace string) *claims {
	c := &claims{registry: r, provisioner: provisioner, namespace: namespace}
	r.claims = append(r.claims, c)

	return c
}

// set replaces everything that the provisioner wants.
func (c *claims) set(objects map[claim]bool, folders map[folderKey]bool) {
	c.objects, c.folders = objects, folders
}

// winner returns the provisioner that provides an object if several want it, or
// "" if that is c.
func (c *claims) winner(kind schema.GroupKind, name string) string {
	for _, other := range c.registry.claims {
		if other == c {
			break
		}

		if other.namespace == c.namespace && other.objects[claim{kind, name}] {
			return other.provisioner
		}
	}

	return ""
}

// wantedByOthers reports whether an object must stay, even if c doesn't want it.
func (c *claims) wantedByOthers(kind schema.GroupKind, name string) bool {
	for _, other := range c.registry.claims {
		if other != c && other.namespace == c.namespace && other.objects[claim{kind, name}] {
			return true
		}
	}

	return false
}

// definesFolder reports whether there is a manifest for a folder.
func (c *claims) definesFolder(key folderKey) bool {
	for _, other := range c.registry.claims {
		if other.namespace == c.namespace && other.folders[key] {
			return true
		}
	}

	return false
}
