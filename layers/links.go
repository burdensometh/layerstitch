package layers

import (
	"fmt"
	"sort"

	"layerstitch/oci"
)

// HardLink describes how a hard-link entry is grouped before any root is built.
// Target is the final path the entry joins: a file written by this layer when
// InLayer is true, or the inherited path the entry names otherwise.
type HardLink struct {
	Path    string `json:"path"`
	Target  string `json:"target"`
	InLayer bool   `json:"inLayer"`
}

// resolution is the final target of a written entry: its own path for a
// current-layer file, or the file a hard link ultimately joins.
type resolution struct {
	Target  string
	InLayer bool
}

// HardLinks reports the layer's hard-link bindings in path order. The binding
// is the result of resolving chains through later entries of the same layer.
func (p Plan) HardLinks() []HardLink {
	links := make([]HardLink, 0)
	for _, entry := range p.Entries {
		if entry.Kind == Hardlink {
			links = append(links, HardLink{Path: entry.Path, Target: entry.Resolved, InLayer: entry.InLayer})
		}
	}
	sort.Slice(links, func(i, j int) bool { return links[i].Path < links[j].Path })
	return links
}

// resolveHardLinks rewrites each hard-link entry to the final path it joins.
// A path written later in the same layer, either directly or through another
// hard link, takes precedence over an inherited path with the same name. When
// the layer writes no such entry the archive target is kept for the inherited
// file, which is validated against a parent or the filesystem during apply.
//
// An entry always binds to the final target, even when the path it names is
// itself linked, so later entries and an actual root report the same group.
func resolveHardLinks(entries []Entry) error {
	index := make(map[string]int, len(entries))
	for i := range entries {
		index[entries[i].Path] = i
	}
	const (
		visiting uint8 = iota + 1
		settled
	)
	state := make([]uint8, len(entries))
	var resolve func(int) (resolution, error)
	resolve = func(i int) (resolution, error) {
		entry := &entries[i]
		if entry.Kind != Hardlink {
			return resolution{Target: entry.Path, InLayer: true}, nil
		}
		if state[i] == settled {
			return resolution{Target: entry.Resolved, InLayer: entry.InLayer}, nil
		}
		if state[i] == visiting {
			return resolution{}, fmt.Errorf("%w: hard link cycle at %q", oci.ErrInvalid, entry.Path)
		}
		state[i] = visiting
		target := entry.Link
		var out resolution
		if j, written := index[target]; written {
			switch entries[j].Kind {
			case File:
				out = resolution{Target: target, InLayer: true}
			case Hardlink:
				var err error
				if out, err = resolve(j); err != nil {
					return resolution{}, err
				}
			case Directory:
				return resolution{}, fmt.Errorf("%w: hard link %q targets directory %q", oci.ErrInvalid, entry.Path, target)
			case Symlink:
				return resolution{}, fmt.Errorf("%w: hard link %q targets symbolic link %q", oci.ErrInvalid, entry.Path, target)
			default:
				return resolution{}, fmt.Errorf("%w: hard link %q targets unsupported entry %q", oci.ErrInvalid, entry.Path, target)
			}
		} else {
			out = resolution{Target: target, InLayer: false}
		}
		entry.Resolved, entry.InLayer = out.Target, out.InLayer
		state[i] = settled
		return out, nil
	}
	for i := range entries {
		if entries[i].Kind != Hardlink {
			continue
		}
		if _, err := resolve(i); err != nil {
			return err
		}
	}
	return nil
}
