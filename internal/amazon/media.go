package amazon

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// Find is the strict target-scoped lookup. Its result may only describe nodes
// already at the requested parent.
func (c *Client) Find(ctx context.Context, content bridge.Content) (nodes []bridge.Node, err error) {
	if !validMD5(content.MD5) || content.Size < 0 {
		return nil, &bridge.Error{Code: bridge.Protocol}
	}
	root, parent, err := c.destination(ctx, content.ParentID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			c.invalidateParent(parent)
		}
	}()
	page, err := c.sdk.QueryNodes(ctx, aphotos.NodeQueryOptions{
		Filter: aphotos.NewFilter().Kind(aphotos.NodeKindFile).Status(aphotos.NodeStatusAvailable).
			MD5(content.MD5).ParentID(parent),
		Limit: 200,
	})
	if err != nil {
		return nil, classify(err)
	}
	// Only a complete zero or unique match can authorize an absence decision.
	if !uniquePage(page) {
		return nil, &bridge.Error{Code: bridge.Unconfirmed}
	}
	target := parent
	if parent == root.ID {
		// The bridge represents the authenticated root as an empty parent.
		target = ""
	}
	nodes = make([]bridge.Node, 0, len(page.Items))
	for i := range page.Items {
		if !slices.Contains(page.Items[i].Parents, parent) {
			return nil, &bridge.Error{Code: bridge.Unconfirmed}
		}
		node, err := c.verifiedNode(ctx, &page.Items[i], root, target)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(node.MD5, content.MD5) || node.Size != content.Size ||
			node.ParentID != target || node.AlbumOnly {
			return nil, &bridge.Error{Code: bridge.Unconfirmed}
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

// FindExisting performs the controlled account-wide MD5 lookup. A zero ID
// means the complete enumeration proved that no candidate exists. A single
// AVAILABLE, owned node is re-read and its placement verified; multiple
// matches and incomplete pagination remain unconfirmed.
func (c *Client) FindExisting(ctx context.Context, content bridge.Content) (node bridge.Node, err error) {
	if !validMD5(content.MD5) || content.Size < 0 {
		return bridge.Node{}, &bridge.Error{Code: bridge.Protocol}
	}
	root, parent, err := c.destination(ctx, content.ParentID)
	if err != nil {
		return bridge.Node{}, err
	}
	defer func() {
		if err != nil {
			c.invalidateParent(parent)
		}
	}()
	page, err := c.sdk.QueryNodes(ctx, aphotos.NodeQueryOptions{
		Filter: aphotos.NewFilter().Kind(aphotos.NodeKindFile).Status(aphotos.NodeStatusAvailable).
			MD5(content.MD5),
		Limit: 200,
	})
	if err != nil {
		return bridge.Node{}, classify(err)
	}
	if !uniquePage(page) {
		return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
	}
	if len(page.Items) == 0 {
		return bridge.Node{}, nil
	}
	id := page.Items[0].ID
	if id == "" {
		return bridge.Node{}, &bridge.Error{Code: bridge.Protocol}
	}
	// A search hit is a pointer. Re-read the node and its parents before reuse.
	n, err := c.remoteNode(ctx, id)
	if err != nil {
		return bridge.Node{}, err
	}
	verified, err := c.verifiedNode(ctx, n, root, content.ParentID)
	if err != nil {
		return bridge.Node{}, err
	}
	if verified.ID != id || verified.Size != content.Size || !strings.EqualFold(verified.MD5, content.MD5) {
		return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
	}
	return verified, nil
}

func (c *Client) Upload(ctx context.Context, content bridge.Content, body io.Reader) (node bridge.Node, err error) {
	if !validMD5(content.MD5) || content.Size < 0 || body == nil ||
		strings.TrimSpace(content.Name) == "" || content.Name == "." || content.Name == ".." ||
		strings.ContainsAny(content.Name, "/\\\r\n") {
		return bridge.Node{}, &bridge.Error{Code: bridge.Protocol}
	}
	root, parent, err := c.destination(ctx, content.ParentID)
	if err != nil {
		return bridge.Node{}, err
	}
	defer func() {
		if err != nil {
			c.invalidateParent(parent)
		}
	}()
	result, err := c.sdk.Upload(ctx, aphotos.UploadRequest{
		Name: content.Name, ParentNodeID: parent, Body: body, Size: content.Size,
		ContentType: content.MIME, ConflictPolicy: aphotos.ConflictFail,
	})
	if err != nil {
		return bridge.Node{}, uncertainWrite(err, false)
	}
	if result == nil || result.Status != aphotos.TransferConfirmed || result.NodeID == "" ||
		result.Bytes != content.Size || !strings.EqualFold(result.MD5, content.MD5) {
		return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
	}
	remote, err := c.remoteNode(ctx, result.NodeID)
	if err != nil {
		return bridge.Node{}, unconfirmed(err)
	}
	target := parent
	if parent == root.ID {
		target = ""
	}
	verified, err := c.verifiedNode(ctx, remote, root, target)
	if err != nil {
		return bridge.Node{}, unconfirmed(err)
	}
	if verified.ID != result.NodeID || verified.Size != content.Size ||
		!strings.EqualFold(verified.MD5, content.MD5) || verified.ParentID != target || verified.AlbumOnly {
		return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
	}
	return verified, nil
}

// GetNode re-reads one known node against the root target and verifies its
// content, ownership and placement.
func (c *Client) GetNode(ctx context.Context, id string) (bridge.Node, error) {
	root, err := c.root(ctx)
	if err != nil {
		return bridge.Node{}, err
	}
	n, err := c.remoteNode(ctx, id)
	if err != nil {
		return bridge.Node{}, err
	}
	return c.verifiedNode(ctx, n, root, "")
}

func uncertainWrite(err error, albumCreate bool) error {
	// Cancellation after dispatch cannot prove whether a mutation committed.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &bridge.Error{Code: bridge.Unconfirmed}
	}
	mapped := classify(err)
	var remote *bridge.Error
	if errors.As(mapped, &remote) && (remote.Code == bridge.Unavailable || remote.Code == bridge.Protocol ||
		(albumCreate && remote.Code == bridge.Conflict)) {
		return &bridge.Error{Code: bridge.Unconfirmed, RetryAfter: remote.RetryAfter}
	}
	return mapped
}

// Verification errors occur after a mutation may already have committed.
func unconfirmed(err error) error {
	result := &bridge.Error{Code: bridge.Unconfirmed}
	var remote *bridge.Error
	if errors.As(err, &remote) || errors.As(classify(err), &remote) {
		result.RetryAfter = remote.RetryAfter
	}
	return result
}
