package amazon

import (
	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// favoriteNodeScan proves the node is an available, owned FILE whose content
// still matches the evidence recorded when the durable mapping was verified.
func favoriteNodeScan(n, root *aphotos.Node, content bridge.Content, scan nodeRawScan) error {
	if n == nil || n.Status != aphotos.NodeStatusAvailable {
		return &bridge.Error{Code: bridge.Unconfirmed}
	}
	_, err := verifyOwnedFileScan(n, root, &content, scan)
	return err
}

func scanFavoriteNode(n, root *aphotos.Node, content bridge.Content) (nodeRawScan, error) {
	var scan nodeRawScan
	if n == nil {
		return scan, &bridge.Error{Code: bridge.Unconfirmed}
	}
	scan = scanNodeRaw(n.Raw, true, true)
	if err := favoriteNodeScan(n, root, content, scan); err != nil {
		return scan, err
	}
	return scan, nil
}

// parseFavoriteSettings reads settings presence, favorite presence and the
// favorite value. An absent or null settings object is a proven false; once the
// object exists, a missing or null favorite key is unknown.
func parseFavoriteSettings(n *aphotos.Node) (settings, field, value bool, err error) {
	if n == nil {
		return false, false, false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	settings, field, value, ok := scanNodeRaw(n.Raw, false, true).favoriteSettings()
	if !ok {
		return false, false, false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	return settings, field, value, nil
}

func favoriteValueScan(scan nodeRawScan) (bool, error) {
	settings, field, value, ok := scan.favoriteSettings()
	if !ok {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	if settings && !field {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	return value, nil
}

// favoriteValue decodes the raw favorite setting. The SDK's typed
// NodeSettings.Favorite is a plain bool, so a settings object without the key
// decodes as a synthetic false; presence must come from Raw.
func favoriteValue(n *aphotos.Node) (bool, error) {
	if n == nil {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	return favoriteValueScan(scanNodeRaw(n.Raw, false, true))
}
