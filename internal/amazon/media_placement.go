package amazon

import (
	"context"
	"slices"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func (c *Client) destination(ctx context.Context, parent string) (*aphotos.Node, string, error) {
	root, err := c.root(ctx)
	if err != nil {
		return nil, "", err
	}
	if parent == "" {
		parent = root.ID
	}
	if parent != root.ID {
		if !c.cache.verified(parent) {
			n, err := c.sdk.GetNode(ctx, parent)
			if err != nil {
				c.cache.drop(parent)
				return nil, "", classify(err)
			}
			if n.ID != parent || n.Kind != aphotos.NodeKindFolder || n.Status != aphotos.NodeStatusAvailable ||
				root.OwnerID == "" || n.OwnerID != root.OwnerID {
				c.cache.drop(parent)
				return nil, "", &bridge.Error{Code: bridge.Unconfirmed}
			}
			c.cache.store(parent)
		}
	}
	return root, parent, nil
}

func (c *Client) invalidateParent(parent string) {
	c.cache.drop(parent)
}

// placed classifies a verified media node against its parents. target is the
// requested destination folder (the authenticated root when empty). The root
// and target folders were already verified by the caller; every other parent
// must be re-read to prove kind, status and ownership. A node with no folder
// parent but at least one owned album is an album-only copy.
func (c *Client) placed(ctx context.Context, media bridge.Node, n, root *aphotos.Node, target string) (bridge.Node, error) {
	if target == "" {
		target = root.ID
	}
	node := media
	if len(n.Parents) == 1 {
		id := n.Parents[0]
		if id == "" {
			return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
		}
		kind := aphotos.NodeKindFolder
		if id != root.ID && id != target {
			parent, err := c.remoteNode(ctx, id)
			if err != nil {
				return bridge.Node{}, err
			}
			if parent.Status != aphotos.NodeStatusAvailable || parent.OwnerID != root.OwnerID {
				return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
			}
			kind = parent.Kind
		}
		switch kind {
		case aphotos.NodeKindFolder:
			if id == target {
				if target != root.ID {
					node.ParentID = target
				}
			} else {
				node.ParentID = id
			}
			return node, nil
		case aphotos.NodeKindVisualCollection:
			node.ParentID, node.AlbumOnly = "", true
			return node, nil
		default:
			return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
		}
	}
	var folders, albums []string
	seen := map[string]bool{}
	for _, id := range n.Parents {
		if id == "" || seen[id] {
			return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
		}
		seen[id] = true
		// The root and an explicit target were verified by destination().
		kind := aphotos.NodeKindFolder
		if id != root.ID && id != target {
			parent, err := c.remoteNode(ctx, id)
			if err != nil {
				return bridge.Node{}, err
			}
			if parent.Status != aphotos.NodeStatusAvailable || parent.OwnerID != root.OwnerID {
				return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
			}
			kind = parent.Kind
		}
		switch kind {
		case aphotos.NodeKindFolder:
			folders = append(folders, id)
		case aphotos.NodeKindVisualCollection:
			albums = append(albums, id)
		default:
			return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
		}
	}
	switch {
	case slices.Contains(folders, target):
		// The bridge represents the authenticated root as an empty parent.
		if target != root.ID {
			node.ParentID = target
		}
		return node, nil
	case len(folders) == 1:
		node.ParentID = folders[0]
		return node, nil
	case len(folders) == 0 && len(albums) > 0:
		node.ParentID, node.AlbumOnly = "", true
		return node, nil
	}
	return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
}

func (c *Client) verifiedNode(ctx context.Context, n, root *aphotos.Node, target string) (bridge.Node, error) {
	media, err := verifiedMedia(n, root)
	if err != nil {
		return bridge.Node{}, err
	}
	return c.placed(ctx, media, n, root, target)
}
