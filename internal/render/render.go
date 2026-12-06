// Package render renders a kustomization directory to one YAML stream. It is
// the only renderer of this repository: `make install-yaml` writes
// dist/install.yaml with it and a test compares the file with it, so the two
// can never disagree because of two versions of kustomize.
package render

import (
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// Render builds the kustomization in dir.
func Render(dir string) ([]byte, error) {
	opts := krusty.MakeDefaultOptions()
	// The legacy order puts Namespaces, CRDs and ClusterRoles first, which a
	// plain `kubectl apply -f` needs: it applies objects in the order of the file.
	opts.Reorder = krusty.ReorderOptionLegacy
	k := krusty.MakeKustomizer(opts)
	m, err := k.Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		return nil, err
	}
	return m.AsYaml()
}
