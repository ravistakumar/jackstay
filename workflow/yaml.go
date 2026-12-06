package workflow

import (
	"path/filepath"
	"strings"

	"github.com/ravistakumar/jackstay/internal/yamlite"
)

// This file reads a YAML workflow into the same tree the JSON path builds,
// so that the schema checks in validate.go are shared. YAML scalars are all
// strings; each is marked as coming from YAML, which lets the checks read a
// number or a boolean from it where JSON would insist on the right type.

// IsYAML reports whether a workflow file called name is YAML: whether its
// extension is .yaml or .yml, in any case. Every other file is JSON.
func IsYAML(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".yaml", ".yml":
		return true
	}
	return false
}

// fromYAML converts a yamlite tree into a node tree. Offsets still point
// into the YAML source.
func fromYAML(y *yamlite.Node) *node {
	switch y.Kind {
	case yamlite.Mapping:
		n := &node{kind: kObject, off: y.Off, members: make([]member, len(y.Members))}
		for i, m := range y.Members {
			n.members[i] = member{key: m.Key, keyOff: m.KeyOff, val: fromYAML(m.Value)}
		}
		return n
	case yamlite.Sequence:
		n := &node{kind: kArray, off: y.Off, elems: make([]*node, len(y.Items))}
		for i, it := range y.Items {
			n.elems[i] = fromYAML(it)
		}
		return n
	}
	return &node{kind: kString, off: y.Off, str: y.Value, yaml: true}
}
