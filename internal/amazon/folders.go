package amazon

import (
	"context"
	"strings"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// EnsureFolder resolves the configured destination folder under the account
// root and returns its verified node ID. An "id:"-prefixed target is verified
// directly. A name requires exactly one available owned match; none creates a
// new folder, and multiple matches can never be adopted.
func (c *Client) EnsureFolder(ctx context.Context, target string) (string, error) {
	root, err := c.root(ctx)
	if err != nil {
		return "", err
	}
	if id, isID := strings.CutPrefix(target, "id:"); isID {
		n, err := c.remoteNode(ctx, id)
		if err != nil {
			return "", err
		}
		if n.Kind != aphotos.NodeKindFolder || n.Status != aphotos.NodeStatusAvailable ||
			root.OwnerID == "" || n.OwnerID != root.OwnerID {
			return "", &bridge.Error{Code: bridge.Unconfirmed}
		}
		return n.ID, nil
	}
	var matches []string
	for offset := 0; ; {
		nodes, count, err := c.sdk.ListFolders(ctx, root.ID, 200, offset)
		if err != nil {
			return "", classify(err)
		}
		for _, n := range nodes {
			if n.ID == "" || n.Kind != aphotos.NodeKindFolder || n.Status != aphotos.NodeStatusAvailable ||
				root.OwnerID == "" || n.OwnerID != root.OwnerID {
				return "", &bridge.Error{Code: bridge.Unconfirmed}
			}
			if n.Name == target {
				matches = append(matches, n.ID)
			}
		}
		offset += len(nodes)
		if len(nodes) == 0 || offset >= count {
			break
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
	default:
		return "", &bridge.Error{Code: bridge.Unconfirmed}
	}
	created, err := c.sdk.CreateFolder(ctx, target, root.ID)
	if err != nil {
		return "", uncertainWrite(err, true)
	}
	if created == nil || created.ID == "" {
		return "", &bridge.Error{Code: bridge.Unconfirmed}
	}
	n, err := c.remoteNode(ctx, created.ID)
	if err != nil {
		return "", err
	}
	if n.Kind != aphotos.NodeKindFolder || n.Status != aphotos.NodeStatusAvailable ||
		root.OwnerID == "" || n.OwnerID != root.OwnerID || n.Name != target {
		return "", &bridge.Error{Code: bridge.Unconfirmed}
	}
	return n.ID, nil
}
