//go:build linux && amd64

package fileversion

// This file holds the symbolic links of the pre-image.
//
// The ordinary file manifest does not store the targets of the links, so
// they are kept in a sidecar of their own. The copy creates every link
// with the target bytes the pre-image recorded, and it never resolves a
// target on the host: a link that points outside the stage is a link, not
// a path the host follows.
//
// The sidecar is the seam for the capture that records links: a host that
// captures symbolic links publishes the sidecar and binds it to the
// pre-image with NewPreimageWithLinks. The capture lane of this build
// records no links yet, so the sidecar is empty in every run it makes.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// readStageLinks reads the links of the pre-image from its sidecar.
//
// The ordinary file manifest does not store the targets of the links, so
// they are kept in a sidecar of their own. A pre-image without a sidecar
// holds no link; a sidecar that cannot be read is an error, never an
// empty set of links.
func readStageLinks(repo *Workspace, name string) (map[string]stageLink, error) {
	if name == "" {
		return nil, nil
	}
	data, err := repo.captureBlob(name)
	if err != nil {
		return nil, fmt.Errorf("the link sidecar of the pre-image cannot be read: %w", err)
	}
	var links []stageLink
	if err := json.Unmarshal(data, &links); err != nil {
		return nil, fmt.Errorf("%w: the link sidecar of the pre-image is malformed: %v", ErrInvalid, err)
	}
	out := make(map[string]stageLink, len(links))
	for _, link := range links {
		if link.Path == "" || link.Target == "" {
			return nil, fmt.Errorf("%w: the link sidecar of the pre-image holds an empty entry", ErrInvalid)
		}
		if _, duplicate := out[link.Path]; duplicate {
			return nil, fmt.Errorf("%w: the link sidecar of the pre-image names %q twice", ErrInvalid, link.Path)
		}
		out[link.Path] = link
	}
	return out, nil
}

// materializeStageLinks creates the links of the pre-image in the stage.
//
// The link is created with the target bytes the pre-image recorded. The
// target is never resolved on the host: a link that points outside the
// stage is a link, not a path the host follows.
func materializeStageLinks(req materializeRequest, links map[string]stageLink) error {
	paths := make([]string, 0, len(links))
	for path := range links {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		link := links[path]
		target := filepath.Join(req.tree, filepath.FromSlash(path))
		parent := filepath.Dir(target)
		info, err := os.Stat(parent)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("%w: the link %q has no directory in the pre-image", ErrInvalid, path)
		}
		if err := os.Symlink(link.Target, target); err != nil {
			return fmt.Errorf("the link %q cannot be created: %w", path, err)
		}
	}
	return nil
}
