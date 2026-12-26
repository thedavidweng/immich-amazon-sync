package amazon

import (
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// trashTarget proves the node is an owned FILE whose content still matches the
// evidence recorded when the mapping was verified. A trashed node may omit
// content properties, so metadata matching is required only while it is still
// available.
func trashTarget(n, root *aphotos.Node, content bridge.Content) error {
	_, err := verifyOwnedFile(n, root, &content)
	return err
}
