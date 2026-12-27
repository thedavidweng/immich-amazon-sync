package amazon

import (
	"context"
	"errors"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// ReadFavorite re-reads one verified, owned node and returns its favorite
// setting. The retained raw payload must contain an explicit settings.favorite
// boolean; an absent settings object or key is unknown, never false.
func (c *Client) ReadFavorite(ctx context.Context, content bridge.Content, nodeID string) (bool, error) {
	if nodeID == "" || !validMD5(content.MD5) || content.Size < 0 {
		return false, &bridge.Error{Code: bridge.Protocol}
	}
	root, err := c.root(ctx)
	if err != nil {
		return false, err
	}
	n, err := c.remoteNode(ctx, nodeID)
	if err != nil {
		return false, err
	}
	scan, err := scanFavoriteNode(n, root, content)
	if err != nil {
		return false, err
	}
	return favoriteValueScan(scan)
}

// SetFavorite ensures one verified, owned node carries the requested favorite
// value. It reads the authoritative field first, so an unstar is only ever
// issued against an explicit remote true; performs at most one mutation; and
// re-reads the outcome. The SDK's mutation response is never treated as proof.
// A lost or timed-out mutation therefore leaves the node unconfirmed and the
// next call begins with a fresh read instead of another write.
func (c *Client) SetFavorite(ctx context.Context, content bridge.Content, nodeID string, favorite bool) error {
	if nodeID == "" || !validMD5(content.MD5) || content.Size < 0 {
		return &bridge.Error{Code: bridge.Protocol}
	}
	root, err := c.root(ctx)
	if err != nil {
		return err
	}
	n, err := c.remoteNode(ctx, nodeID)
	if err != nil {
		return err
	}
	scan, err := scanFavoriteNode(n, root, content)
	if err != nil {
		return err
	}
	observed, err := favoriteValueScan(scan)
	if err != nil {
		return err
	}
	if observed == favorite {
		return nil
	}
	if err := c.sdk.SetFavorite(ctx, []string{nodeID}, favorite); err != nil {
		return favoriteUncertain(err)
	}
	after, err := c.remoteNode(ctx, nodeID)
	if err != nil {
		return &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	scan, err = scanFavoriteNode(after, root, content)
	if err != nil {
		return &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	_, field, value, ok := scan.favoriteSettings()
	if !ok || !field || value != favorite {
		// The requested change must be visible as an explicit value; a payload
		// without one cannot prove the write committed.
		return &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	return nil
}

// favoriteUncertain maps a mutation whose committed state is unknowable to the
// finite favorite code. Definite remote rejections keep their own code.
func favoriteUncertain(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &bridge.Error{Code: bridge.FavoriteUnconfirmed}
	}
	mapped := classify(err)
	var remote *bridge.Error
	if errors.As(mapped, &remote) && (remote.Code == bridge.Unavailable || remote.Code == bridge.Protocol ||
		remote.Code == bridge.Conflict || remote.Code == bridge.Unconfirmed) {
		return &bridge.Error{Code: bridge.FavoriteUnconfirmed, RetryAfter: remote.RetryAfter}
	}
	return mapped
}
