package amazon

import (
	"strings"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// trashTarget proves the node is an owned FILE whose content still matches the
// evidence recorded when the mapping was verified. A trashed node may omit
// content properties, so metadata matching is required only while it is still
// available.
func trashTarget(n, root *aphotos.Node, content bridge.Content) error {
	if n == nil || n.ID == "" || n.Kind != aphotos.NodeKindFile ||
		root.OwnerID == "" || n.OwnerID != root.OwnerID {
		return &bridge.Error{Code: bridge.Unconfirmed}
	}
	switch n.Status {
	case aphotos.NodeStatusAvailable:
		if n.ContentProperties == nil || !validMD5(n.ContentProperties.MD5) {
			return &bridge.Error{Code: bridge.Unconfirmed}
		}
		size, err := explicitBytes(n)
		if err != nil {
			return err
		}
		if size != content.Size || !strings.EqualFold(n.ContentProperties.MD5, content.MD5) {
			return &bridge.Error{Code: bridge.Unconfirmed}
		}
		return nil
	case aphotos.NodeStatusTrash:
		return nil
	default:
		return &bridge.Error{Code: bridge.Unconfirmed}
	}
}
