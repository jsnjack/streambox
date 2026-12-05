package server

import (
	"context"

	"streambox/internal/media"
	"streambox/internal/renderer"
)

// tvLibrary describes this server's videos to the Play on TV API.
type tvLibrary struct{ s *Server }

// Media returns a video with links under base, described the way Browse
// describes it, because Samsung TVs check the description against what
// they accept when browsing. At home the original always fits, so it
// ignores quality; a relay asks /relay/media instead.
func (l tvLibrary) Media(_ context.Context, id, base, _ string) (renderer.Media, error) {
	obj, ok := l.s.cfg.Library.Get(id)
	item, isItem := obj.(*media.Item)
	if !ok || !isItem {
		return renderer.Media{}, renderer.ErrUnknownVideo
	}
	info, _ := l.s.playback.cached(item.Path)
	return renderer.Media{
		URL:      base + "/files/" + item.ID,
		Title:    item.Title,
		MIMEType: item.MIMEType,
		Metadata: l.s.buildDIDL(didlView{base: base}, []media.Object{item}, item.ParentID),
		Duration: info.Duration,
	}, nil
}

// Next returns the video after id in its folder, or "" for the last one.
func (l tvLibrary) Next(_ context.Context, id string) (string, error) {
	return nextItem(l.s.cfg.Library, id), nil
}

// nextItem returns the ID of the video after id in its folder, which lists
// files by name, so the next episode of a series in most cases.
func nextItem(library *media.Library, id string) string {
	obj, ok := library.Get(id)
	if !ok {
		return ""
	}
	found := false
	for _, sibling := range library.Children(obj.GetParentID()) {
		if _, isItem := sibling.(*media.Item); !isItem {
			continue
		}
		if found {
			return sibling.GetID()
		}
		found = sibling.GetID() == id
	}
	return ""
}
