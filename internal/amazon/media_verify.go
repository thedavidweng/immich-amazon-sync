package amazon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

func validMD5(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func lowercaseMD5(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'F' {
			return strings.ToLower(s)
		}
	}
	return s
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

type strictInt64 int64

func (v *strictInt64) UnmarshalJSON(data []byte) error {
	value, ok := parseStrictInt64(data)
	if !ok {
		return errors.New("invalid strict int64")
	}
	*v = strictInt64(value)
	return nil
}

func parseStrictInt64(data []byte) (int64, bool) {
	if len(data) == 0 {
		return 0, false
	}
	if data[0] == '"' {
		if len(data) < 2 || data[len(data)-1] != '"' {
			return 0, false
		}
		quoted := data[1 : len(data)-1]
		data = quoted
		if bytes.IndexByte(quoted, '\\') >= 0 {
			var decoded [20]byte
			out := 0
			for i := 0; i < len(quoted); i++ {
				c := quoted[i]
				if c == '\\' {
					i++
					if i >= len(quoted) {
						return 0, false
					}
					switch quoted[i] {
					case '"', '\\', '/':
						c = quoted[i]
					case 'u':
						if i+4 >= len(quoted) {
							return 0, false
						}
						value := 0
						for _, digit := range quoted[i+1 : i+5] {
							value *= 16
							switch {
							case digit >= '0' && digit <= '9':
								value += int(digit - '0')
							case digit >= 'a' && digit <= 'f':
								value += int(digit-'a') + 10
							case digit >= 'A' && digit <= 'F':
								value += int(digit-'A') + 10
							default:
								return 0, false
							}
						}
						if value > 127 {
							return 0, false
						}
						c = byte(value)
						i += 4
					default:
						return 0, false
					}
				}
				if out == len(decoded) {
					return 0, false
				}
				decoded[out] = c
				out++
			}
			data = decoded[:out]
		}
	}
	if len(data) == 0 {
		return 0, false
	}
	negative := data[0] == '-'
	if negative {
		data = data[1:]
	}
	if len(data) == 0 || (len(data) > 1 && data[0] == '0') {
		return 0, false
	}
	var value uint64
	var limit uint64 = 1<<63 - 1
	if negative {
		limit = 1 << 63
	}
	for _, c := range data {
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := uint64(c - '0')
		if value > (limit-digit)/10 {
			return 0, false
		}
		value = value*10 + digit
	}
	if negative {
		if value == 1<<63 {
			return -1 << 63, true
		}
		return -int64(value), true
	}
	return int64(value), true
}

type explicitSizeDecoder struct {
	buf bytes.Buffer
	dec *jsontext.Decoder
}

var explicitSizeDecoders = sync.Pool{New: func() any {
	pooled := new(explicitSizeDecoder)
	pooled.dec = jsontext.NewDecoder(&pooled.buf, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	return pooled
}}

func jsonKeyEqual(name, exact string) bool {
	return name == exact || strings.EqualFold(name, exact)
}

// scanExplicitSize walks the object once and keeps only the strict size scalar;
// unrelated values are skipped without decoding them into Go values.
func scanExplicitSize(dec *jsontext.Decoder) (int64, bool) {
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != jsontext.KindBeginObject {
		return 0, false
	}
	var size int64
	present := false
	for dec.PeekKind() != jsontext.KindEndObject {
		key, err := dec.ReadToken()
		if err != nil || key.Kind() != jsontext.KindString {
			return 0, false
		}
		if !jsonKeyEqual(key.String(), "contentProperties") {
			if err := dec.SkipValue(); err != nil {
				return 0, false
			}
			continue
		}
		switch dec.PeekKind() {
		case jsontext.KindNull:
			if err := dec.SkipValue(); err != nil {
				return 0, false
			}
			continue
		case jsontext.KindBeginObject:
		default:
			return 0, false
		}
		if tok, err = dec.ReadToken(); err != nil || tok.Kind() != jsontext.KindBeginObject {
			return 0, false
		}
		for dec.PeekKind() != jsontext.KindEndObject {
			key, err = dec.ReadToken()
			if err != nil || key.Kind() != jsontext.KindString {
				return 0, false
			}
			if !jsonKeyEqual(key.String(), "size") {
				if err := dec.SkipValue(); err != nil {
					return 0, false
				}
				continue
			}
			raw, err := dec.ReadValue()
			if err != nil {
				return 0, false
			}
			var parsed strictInt64
			if parsed.UnmarshalJSON(raw) != nil {
				size = 0
				present = false
				continue
			}
			size = int64(parsed)
			present = true
		}
		if tok, err = dec.ReadToken(); err != nil || tok.Kind() != jsontext.KindEndObject {
			return 0, false
		}
	}
	tok, err = dec.ReadToken()
	if err != nil || tok.Kind() != jsontext.KindEndObject {
		return 0, false
	}
	if _, err = dec.ReadToken(); err != io.EOF {
		return 0, false
	}
	return size, present
}

func rawExplicitSize(data []byte) (int64, bool) {
	pooled := explicitSizeDecoders.Get().(*explicitSizeDecoder)
	pooled.buf.Reset()
	_, _ = pooled.buf.Write(data)
	pooled.dec.Reset(&pooled.buf, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	defer func() {
		pooled.buf.Reset()
		explicitSizeDecoders.Put(pooled)
	}()
	return scanExplicitSize(pooled.dec)
}

// explicitBytes requires the remote size to be present rather than an SDK zero default.
func explicitBytes(n *aphotos.Node) (int64, error) {
	if n == nil || n.ContentProperties == nil {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	value, ok := rawExplicitSize(n.Raw)
	if !ok || value != n.ContentProperties.Size {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	return value, nil
}

// verifyOwnedFile proves FILE identity and ownership. AVAILABLE nodes must
// also carry explicit digest and size evidence, optionally matching expect;
// TRASH nodes need no content properties because their metadata may already
// have been discarded.
func verifyOwnedFile(n, root *aphotos.Node, expect *bridge.Content) (int64, error) {
	if n == nil || n.ID == "" || n.Kind != aphotos.NodeKindFile ||
		root.OwnerID == "" || n.OwnerID != root.OwnerID {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	if n.Status == aphotos.NodeStatusTrash {
		return 0, nil
	}
	if n.Status != aphotos.NodeStatusAvailable || n.ContentProperties == nil ||
		!validMD5(n.ContentProperties.MD5) || n.ContentProperties.Size < 0 {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	size, err := explicitBytes(n)
	if err != nil {
		return 0, err
	}
	if expect != nil && (size != expect.Size || !strings.EqualFold(n.ContentProperties.MD5, expect.MD5)) {
		return 0, &bridge.Error{Code: bridge.Unconfirmed}
	}
	return size, nil
}

// verifiedMedia accepts a FILE whose content and ownership are authoritative.
func verifiedMedia(n, root *aphotos.Node) (bridge.Node, error) {
	if n == nil || n.Status != aphotos.NodeStatusAvailable {
		return bridge.Node{}, &bridge.Error{Code: bridge.Unconfirmed}
	}
	size, err := verifyOwnedFile(n, root, nil)
	if err != nil {
		return bridge.Node{}, err
	}
	return bridge.Node{ID: n.ID, Name: n.Name, MD5: lowercaseMD5(n.ContentProperties.MD5), Size: size}, nil
}

// uniquePage accepts only one complete page proving zero or one match.
func uniquePage(page *aphotos.Page[aphotos.Node]) bool {
	return page != nil && page.Complete && !page.HasMore && !page.TruncatedByOffsetLimit &&
		page.TotalCount == len(page.Items) && len(page.Items) <= 1 && page.Offset == 0 &&
		page.Limit == 200 && page.NextOffset == 200 && len(page.Warnings) == 0
}
