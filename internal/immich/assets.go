package immich

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

var _ bridge.Source = (*Client)(nil)

func isUUIDv4(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' || s[14] != '4' {
		return false
	}
	switch s[19] {
	case '8', '9', 'a', 'b', 'A', 'B':
	default:
		return false
	}
	for i := 0; i < 36; i++ {
		switch i {
		case 8, 13, 14, 18, 19, 23:
			continue
		}
		if !isHexDigit(s[i]) {
			return false
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	if c >= '0' && c <= '9' {
		return true
	}
	c |= 32
	return c >= 'a' && c <= 'f'
}

func (c *Client) Albums(ctx context.Context) ([]bridge.Album, error) {
	var response []albumResponse
	if err := c.json(ctx, http.MethodGet, "/albums", nil, &response); err != nil {
		return nil, err
	}
	if response == nil {
		return nil, &bridge.Error{Code: bridge.Protocol}
	}
	albums := make([]bridge.Album, 0, len(response))
	for _, a := range response {
		album, err := a.album()
		if err != nil {
			return nil, err
		}
		albums = append(albums, album)
	}
	return albums, nil
}

func (c *Client) Album(ctx context.Context, id string) (bridge.Album, error) {
	if !isUUIDv4(id) {
		return bridge.Album{}, &bridge.Error{Code: bridge.Protocol}
	}
	version, err := c.cachedVersion(ctx)
	if err != nil {
		return bridge.Album{}, err
	}
	a, err := c.albumMetadata(ctx, id, version)
	if err != nil {
		return bridge.Album{}, err
	}
	return a.album()
}

func (c *Client) albumMetadata(ctx context.Context, id, version string) (albumResponse, error) {
	path := "/albums/" + id
	if strings.HasPrefix(version, "2.") {
		path += "?withoutAssets=true"
	}
	var a albumResponse
	if err := c.json(ctx, http.MethodGet, path, nil, &a); err != nil {
		return albumResponse{}, err
	}
	if a.ID != id {
		return albumResponse{}, &bridge.Error{Code: bridge.Protocol}
	}
	return a, nil
}

func (c *Client) Assets(ctx context.Context, scope bridge.Scope, cursor string) (bridge.Page, error) {
	if scope.Library == (scope.AlbumID != "") || (scope.AlbumID != "" && !isUUIDv4(scope.AlbumID)) ||
		(scope.AssetID != "" && !isUUIDv4(scope.AssetID)) {
		return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
	}
	version, err := c.cachedVersion(ctx)
	if err != nil {
		return bridge.Page{}, err
	}
	major, err := versionMajor(version)
	if err != nil {
		return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
	}
	if major != 2 && major != 3 && major != 4 {
		return bridge.Page{}, &bridge.Error{Code: bridge.Unsupported}
	}
	if major == 2 && scope.AlbumID != "" {
		album, err := c.albumMetadata(ctx, scope.AlbumID, version)
		if err != nil {
			return bridge.Page{}, err
		}
		if _, err := album.album(); err != nil || album.Shared == nil {
			return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
		}
		if *album.Shared {
			return bridge.Page{}, &bridge.Error{Code: bridge.Unsupported}
		}
	}
	if major == 2 {
		return c.assetsV2(ctx, scope, cursor)
	}
	return c.assetsPage(ctx, scope, cursor, "")
}

type metadataAssetsResponse struct {
	Count    requiredInt            `json:"count"`
	Items    requiredAssetSlice     `json:"items"`
	NextPage requiredNullableString `json:"nextPage"`
}

type metadataSearchResponse struct {
	Assets metadataAssetsResponse `json:"assets"`
}

type metadataSearchRequest struct {
	Page         int      `json:"page"`
	Size         int      `json:"size"`
	WithExif     bool     `json:"withExif"`
	Order        string   `json:"order"`
	WithDeleted  bool     `json:"withDeleted,omitempty"`
	Visibility   string   `json:"visibility,omitempty"`
	AlbumIDs     []string `json:"albumIds,omitempty"`
	ID           string   `json:"id,omitempty"`
	UpdatedAfter string   `json:"updatedAfter,omitempty"`
}

func appendJSONString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, s[start:i]...)
		dst = append(dst, '\\')
		switch c {
		case '"', '\\':
			dst = append(dst, c)
		case '\b':
			dst = append(dst, 'b')
		case '\f':
			dst = append(dst, 'f')
		case '\n':
			dst = append(dst, 'n')
		case '\r':
			dst = append(dst, 'r')
		case '\t':
			dst = append(dst, 't')
		default:
			dst = append(dst, 'u', '0', '0', hex[c>>4], hex[c&15])
		}
		start = i + 1
	}
	return append(append(dst, s[start:]...), '"')
}

func (r metadataSearchRequest) appendJSON(dst []byte) []byte {
	dst = append(dst, `{"page":`...)
	dst = strconv.AppendInt(dst, int64(r.Page), 10)
	dst = append(dst, `,"size":`...)
	dst = strconv.AppendInt(dst, int64(r.Size), 10)
	dst = append(dst, `,"withExif":`...)
	dst = strconv.AppendBool(dst, r.WithExif)
	dst = append(dst, `,"order":`...)
	dst = appendJSONString(dst, r.Order)
	if r.WithDeleted {
		dst = append(dst, `,"withDeleted":true`...)
	}
	if r.Visibility != "" {
		dst = append(dst, `,"visibility":`...)
		dst = appendJSONString(dst, r.Visibility)
	}
	if len(r.AlbumIDs) != 0 {
		dst = append(dst, `,"albumIds":[`...)
		for i, id := range r.AlbumIDs {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = appendJSONString(dst, id)
		}
		dst = append(dst, ']')
	}
	if r.ID != "" {
		dst = append(dst, `,"id":`...)
		dst = appendJSONString(dst, r.ID)
	}
	if r.UpdatedAfter != "" {
		dst = append(dst, `,"updatedAfter":`...)
		dst = appendJSONString(dst, r.UpdatedAfter)
	}
	return append(dst, '}')
}

func (c *Client) assetsPage(ctx context.Context, scope bridge.Scope, cursor, visibility string) (bridge.Page, error) {
	page := 1
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 1 || strconv.Itoa(n) != cursor {
			return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
		}
		page = n
	}
	payload := metadataSearchRequest{Page: page, Size: 250, WithExif: true, Order: "asc"}
	if scope.IncludeTrashed {
		payload.WithDeleted = true
	}
	if visibility != "" {
		payload.Visibility = visibility
	}
	if scope.AlbumID != "" {
		payload.AlbumIDs = []string{scope.AlbumID}
	}
	if scope.AssetID != "" {
		payload.ID = scope.AssetID
	}
	if !scope.UpdatedAfter.IsZero() {
		payload.UpdatedAfter = scope.UpdatedAfter.UTC().Format(time.RFC3339Nano)
	}
	var response metadataSearchResponse
	data := payload.appendJSON(make([]byte, 0, 96))
	metadataCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.requestStatusData(metadataCtx, http.MethodPost, "/search/metadata", data, http.StatusOK)
	if err != nil {
		if ctx.Err() == nil && metadataCtx.Err() != nil {
			return bridge.Page{}, &bridge.Error{Code: bridge.Unavailable}
		}
		return bridge.Page{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, bodyBuffer, err := readMetadataBody(resp)
	if err == nil {
		err = decodeMetadataSearchResponse(body, &response)
	}
	releaseMetadataBody(bodyBuffer)
	if err != nil {
		if ctx.Err() != nil {
			return bridge.Page{}, ctx.Err()
		}
		if metadataCtx.Err() != nil {
			return bridge.Page{}, &bridge.Error{Code: bridge.Unavailable}
		}
		return bridge.Page{}, fmt.Errorf("%w: %w", &bridge.Error{Code: bridge.Protocol}, errDecode)
	}
	a := response.Assets
	if !a.Count.present || !a.Items.present || a.Count.value != len(a.Items.values) || len(a.Items.values) > 250 || !a.NextPage.present || a.NextPage.invalid {
		return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
	}
	result := bridge.Page{Assets: make([]bridge.Asset, 0, len(a.Items.values))}
	if !a.NextPage.null {
		if a.NextPage.value != strconv.Itoa(page+1) || len(a.Items.values) == 0 {
			return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
		}
		result.Next = a.NextPage.value
	}
	if page > 1 && len(a.Items.values) == 0 {
		return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
	}
	var seen map[string]bool
	if len(a.Items.values) > 1 {
		seen = make(map[string]bool, len(a.Items.values))
	}
	for _, raw := range a.Items.values {
		asset, err := raw.asset()
		if err != nil {
			return bridge.Page{}, err
		}
		if seen != nil {
			if seen[asset.ID] {
				return bridge.Page{}, &bridge.Error{Code: bridge.Protocol}
			}
			seen[asset.ID] = true
		}
		result.Assets = append(result.Assets, asset)
	}
	return result, nil
}

func (c *Client) Asset(ctx context.Context, id string) (bridge.Asset, error) {
	if !isUUIDv4(id) {
		return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
	}
	var a assetResponse
	if err := c.json(ctx, http.MethodGet, "/assets/"+id, nil, &a); err != nil {
		return bridge.Asset{}, err
	}
	if a.ID != id {
		return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
	}
	return a.asset()
}

func (c *Client) Original(ctx context.Context, id string) (io.ReadCloser, error) {
	if !isUUIDv4(id) {
		return nil, &bridge.Error{Code: bridge.Protocol}
	}
	resp, err := c.request(ctx, http.MethodGet, "/assets/"+id+"/original", nil)
	if err != nil {
		return nil, err
	}
	return &originalStream{ReadCloser: resp.Body, ctx: ctx}, nil
}

type originalStream struct {
	io.ReadCloser
	ctx context.Context
}

func (s *originalStream) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		return n, readError(s.ctx)
	}
	return n, err
}

func (s *originalStream) Close() error {
	if err := s.ReadCloser.Close(); err != nil {
		return readError(s.ctx)
	}
	return nil
}
