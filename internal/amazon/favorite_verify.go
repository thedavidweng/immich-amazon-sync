package amazon

import (
	"encoding/json"
	"strings"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// favoriteNode proves the node is an available, owned FILE whose content still
// matches the evidence recorded when the durable mapping was verified.
func favoriteNode(n, root *aphotos.Node, content bridge.Content) error {
	if n == nil || n.ID == "" || n.Kind != aphotos.NodeKindFile || n.Status != aphotos.NodeStatusAvailable ||
		root.OwnerID == "" || n.OwnerID != root.OwnerID ||
		n.ContentProperties == nil || !validMD5(n.ContentProperties.MD5) {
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
}

// favoriteValue decodes the raw favorite setting. The SDK's typed
// NodeSettings.Favorite is a plain bool, so a settings object without the key
// decodes as a synthetic false; presence must come from Raw.
//
// Amazon omits the whole settings object on a node the account has never
// changed a setting on, and that omission means "not favorited", not "unknown":
// a live ca account returned no settings key at all for an untouched media
// node, and one PATCH made the key appear. An absent settings object is
// therefore an authoritative false. Once a settings object exists, a missing
// or null favorite key is still unknown, because a partial mutation response
// proves nothing about the stored value.
func favoriteValue(n *aphotos.Node) (bool, error) {
	var envelope struct {
		Settings json.RawMessage `json:"settings"`
	}
	if n == nil || json.Unmarshal(n.Raw, &envelope) != nil {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	settings := strings.TrimSpace(string(envelope.Settings))
	if settings == "" || settings == "null" {
		return false, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(envelope.Settings, &fields) != nil {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	field, ok := fields["favorite"]
	if !ok {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	var value *bool
	if json.Unmarshal(field, &value) != nil || value == nil {
		return false, &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	return *value, nil
}

// favoritePresent reports whether the remote payload carried a settings object
// at all, and if so whether it carried an explicit favorite key. Callers use it
// to distinguish a proven false from a mutation response that proves nothing.
func favoritePresent(n *aphotos.Node) (settings, field bool) {
	var envelope struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if n == nil || json.Unmarshal(n.Raw, &envelope) != nil {
		return false, false
	}
	if envelope.Settings == nil {
		return false, false
	}
	_, field = envelope.Settings["favorite"]
	return true, field
}

