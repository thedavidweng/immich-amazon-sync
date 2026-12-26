package amazon

import (
	"encoding/json"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// favoriteNode proves the node is an available, owned FILE whose content still
// matches the evidence recorded when the durable mapping was verified.
func favoriteNode(n, root *aphotos.Node, content bridge.Content) error {
	if n == nil || n.Status != aphotos.NodeStatusAvailable {
		return &bridge.Error{Code: bridge.Unconfirmed}
	}
	_, err := verifyOwnedFile(n, root, &content)
	return err
}

type favoriteSettingsFields struct {
	Favorite *bool `json:"favorite"`
}

type favoriteSettingsEnvelope struct {
	Settings *favoriteSettingsFields `json:"settings"`
}

// parseFavoriteSettings decodes settings presence, favorite presence and the
// favorite value in one pass. An absent or null settings object is a proven
// false; once the object exists, a missing or null favorite key is unknown.
func parseFavoriteSettings(n *aphotos.Node) (settings, field, value bool, err error) {
	if n == nil {
		return false, false, false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	var envelope favoriteSettingsEnvelope
	if json.Unmarshal(n.Raw, &envelope) != nil {
		return false, false, false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	if envelope.Settings == nil {
		return false, false, false, nil
	}
	if envelope.Settings.Favorite == nil {
		return true, false, false, nil
	}
	return true, true, *envelope.Settings.Favorite, nil
}

// favoriteValue decodes the raw favorite setting. The SDK's typed
// NodeSettings.Favorite is a plain bool, so a settings object without the key
// decodes as a synthetic false; presence must come from Raw.
func favoriteValue(n *aphotos.Node) (bool, error) {
	settings, field, value, err := parseFavoriteSettings(n)
	if err != nil {
		return false, err
	}
	if settings && !field {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	return value, nil
}
