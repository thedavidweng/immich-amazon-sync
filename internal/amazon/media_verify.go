package amazon

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func validMD5(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 16
}

// StrictVerification declares that Find, FindExisting and Upload return only
// nodes whose content, ownership and placement were verified against the
// remote ledger, so callers must not re-read them to prove the same facts.
func (c *Client) StrictVerification() bool { return true }

// remoteNode reads one node through the SDK with the metadata deadline and
// without inferring anything about its placement.
func (c *Client) remoteNode(ctx context.Context, id string) (*aphotos.Node, error) {
	n, err := c.sdk.GetNode(ctx, id)
	if err != nil {
		return nil, classify(err)
	}
	if n == nil || n.ID != id {
		return nil, &bridge.Error{Code: bridge.Unconfirmed}
	}
	return n, nil
}

// explicitBytes requires the remote size to be present rather than an SDK zero default.
func explicitBytes(n *aphotos.Node) (int64, error) {
	if n == nil || n.ContentProperties == nil {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	var raw struct {
		ContentProperties struct {
			Size *json.RawMessage `json:"size"`
		} `json:"contentProperties"`
	}
	if json.Unmarshal(n.Raw, &raw) != nil || raw.ContentProperties.Size == nil {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	var size json.Number
	if json.Unmarshal(*raw.ContentProperties.Size, &size) != nil {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	value, err := size.Int64()
	if err != nil || value != n.ContentProperties.Size {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	return value, nil
}

// verifiedMedia accepts a FILE whose content and ownership are authoritative.
func verifiedMedia(n, root *aphotos.Node) (bridge.Node, error) {
	if n == nil || n.ID == "" || n.Kind != aphotos.NodeKindFile || n.Status != aphotos.NodeStatusAvailable ||
		n.ContentProperties == nil || !validMD5(n.ContentProperties.MD5) || n.ContentProperties.Size < 0 ||
		root.OwnerID == "" || n.OwnerID != root.OwnerID {
		return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
	}
	size, err := explicitBytes(n)
	if err != nil {
		return bridge.Node{}, err
	}
	return bridge.Node{ID: n.ID, Name: n.Name, MD5: strings.ToLower(n.ContentProperties.MD5), Size: size}, nil
}

// uniquePage accepts only one complete page proving zero or one match.
func uniquePage(page *aphotos.Page[aphotos.Node]) bool {
	return page != nil && page.Complete && !page.HasMore && !page.TruncatedByOffsetLimit &&
		page.TotalCount == len(page.Items) && len(page.Items) <= 1 && page.Offset == 0 &&
		page.Limit == 200 && page.NextOffset == 200 && len(page.Warnings) == 0
}
