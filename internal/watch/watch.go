// Package watch tells the controller when files under a project folder
// change, so background sync can send them before the next run asks.
package watch

import (
	"context"
	"path/filepath"
	"strings"
)

// Changes reports, on the returned channel, that something under root
// changed (coalesced: one value may stand for many changes). skip says
// whether a changed path, relative to root with forward slashes, is of no
// interest. The channel closes when ctx ends or watching fails.
func Changes(ctx context.Context, root string, skip func(rel string) bool) (<-chan struct{}, error) {
	out := make(chan struct{}, 1)
	notify := func(rel string) {
		rel = filepath.ToSlash(rel)
		if skip != nil && skip(rel) {
			return
		}
		select {
		case out <- struct{}{}:
		default:
		}
	}
	if err := start(ctx, root, notify, func() { close(out) }); err != nil {
		return nil, err
	}
	return out, nil
}

// Under reports whether rel is dir or inside it.
func Under(rel, dir string) bool {
	return rel == dir || strings.HasPrefix(rel, dir+"/")
}
