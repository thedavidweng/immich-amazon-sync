package immich

import (
	"strings"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type albumResponse struct {
	ID     string `json:"id"`
	Name   string `json:"albumName"`
	Count  *int   `json:"assetCount"`
	Shared *bool  `json:"shared"`
}

func (a albumResponse) album() (bridge.Album, error) {
	if !isUUIDv4(a.ID) || a.Count == nil || *a.Count < 0 {
		return bridge.Album{}, &bridge.Error{Code: bridge.Protocol}
	}
	return bridge.Album{ID: a.ID, Name: a.Name, Count: *a.Count}, nil
}

type optionalNullableString struct {
	present bool
	null    bool
	invalid bool
	value   string
}

func (s *optionalNullableString) UnmarshalJSON(data []byte) error {
	cache := jsonStringCachePool.Get().(*jsonStringCache)
	defer jsonStringCachePool.Put(cache)
	return s.unmarshalJSON(data, cache)
}

func (s *optionalNullableString) unmarshalJSON(data []byte, cache *jsonStringCache) error {
	s.present = true
	data = trimJSONSpace(data)
	if isJSONNull(data) {
		s.null = true
		s.invalid = false
		s.value = ""
		return nil
	}
	if len(data) == 0 || data[0] != '"' {
		s.null = false
		s.invalid = true
		s.value = ""
		return nil
	}
	value, n, err := decodeJSONString(data, cache)
	if err != nil || n != len(data) {
		return errInvalidJSONType
	}
	s.null = false
	s.invalid = false
	s.value = value
	return nil
}

type requiredNullableString struct {
	optionalNullableString
}

type optionalBool struct {
	present bool
	null    bool
	value   bool
}

func (b *optionalBool) UnmarshalJSON(data []byte) error {
	b.present = true
	data = trimJSONSpace(data)
	if isJSONNull(data) {
		b.null = true
		b.value = false
		return nil
	}
	b.null = false
	switch {
	case rawTokenIs(data, "true"):
		b.value = true
		return nil
	case rawTokenIs(data, "false"):
		b.value = false
		return nil
	default:
		return errInvalidJSONType
	}
}

type optionalExifInfo struct {
	sizePresent bool
	size        int64
}

func (e *optionalExifInfo) UnmarshalJSON(data []byte) error {
	data = trimJSONSpace(data)
	if isJSONNull(data) {
		e.sizePresent = false
		e.size = 0
		return nil
	}
	object, err := startJSONObject(data, 0)
	if err != nil {
		return errInvalidJSONType
	}
	for {
		rawKey, value, done, err := object.next()
		if err != nil {
			return errInvalidJSONType
		}
		if done {
			break
		}
		isSize := false
		if hasByte(rawKey, '\\') {
			decoded, err := unquoteJSONString(rawKey)
			if err != nil {
				return errInvalidJSONType
			}
			isSize = strings.EqualFold(decoded, "fileSizeInByte")
		} else {
			isSize = equalFoldASCII(rawKey[1:len(rawKey)-1], "fileSizeInByte")
		}
		var n int
		if isSize {
			if len(data)-value >= 4 && isJSONNull(data[value:value+4]) {
				e.sizePresent = false
				e.size = 0
				n = 4
			} else {
				n, err = skipJSONValue(data[value:])
				if err != nil {
					return errInvalidJSONType
				}
				size, err := parseJSONInt64(data[value : value+n])
				if err != nil {
					return errInvalidJSONType
				}
				e.size = size
				e.sizePresent = true
			}
		} else {
			n, err = skipJSONValue(data[value:])
			if err != nil {
				return errInvalidJSONType
			}
		}
		if err := object.endValue(value, n); err != nil {
			return errInvalidJSONType
		}
	}
	if skipJSONSpace(data, object.i) != len(data) {
		return errInvalidJSONType
	}
	return nil
}

type requiredInt struct {
	present bool
	value   int
}

type requiredAssetSlice struct {
	present bool
	values  []bridge.Asset
	err     error
}

type optionalTagSlice struct {
	present bool
	null    bool
	invalid bool
	values  []bridge.Tag
}

func (s *optionalTagSlice) UnmarshalJSON(data []byte) error {
	cache := jsonStringCachePool.Get().(*jsonStringCache)
	defer jsonStringCachePool.Put(cache)
	return s.unmarshalJSON(data, cache)
}

func (s *optionalTagSlice) unmarshalJSON(data []byte, cache *jsonStringCache) error {
	s.present = true
	data = trimJSONSpace(data)
	if isJSONNull(data) {
		s.null = true
		s.invalid = false
		s.values = nil
		return nil
	}
	if len(data) == 0 || data[0] != '[' {
		s.null = false
		s.invalid = true
		s.values = nil
		return nil
	}
	values := make([]bridge.Tag, 0)
	array, err := startJSONArray(data, 0)
	if err != nil {
		return errInvalidJSONType
	}
	for {
		item, done, err := array.next()
		if err != nil {
			return errInvalidJSONType
		}
		if done {
			break
		}
		if data[item] != '{' {
			s.invalid = true
			s.values = nil
			return nil
		}
		object, err := startJSONObject(data, item)
		if err != nil {
			return errInvalidJSONType
		}
		var tag bridge.Tag
		for {
			rawKey, value, done, err := object.next()
			if err != nil {
				return errInvalidJSONType
			}
			if done {
				break
			}
			key, err := tagKey(rawKey)
			if err != nil {
				return errInvalidJSONType
			}
			var n int
			if key != "" {
				if len(data)-value >= 4 && isJSONNull(data[value:value+4]) {
					n = 4
				} else if data[value] != '"' {
					s.invalid = true
					s.values = nil
					return nil
				} else {
					decoded, length, err := decodeJSONString(data[value:], cache)
					if err != nil {
						return errInvalidJSONType
					}
					n = length
					switch key {
					case "id":
						tag.ID = decoded
					case "name":
						tag.Name = decoded
					case "value":
						tag.Value = decoded
					}
				}
			} else {
				n, err = skipJSONValue(data[value:])
				if err != nil {
					return errInvalidJSONType
				}
			}
			if err := object.endValue(value, n); err != nil {
				return errInvalidJSONType
			}
		}
		values = append(values, tag)
		if err := array.endValue(item, object.i-item); err != nil {
			return errInvalidJSONType
		}
	}
	if skipJSONSpace(data, array.i) != len(data) {
		return errInvalidJSONType
	}
	s.null = false
	s.invalid = false
	s.values = values
	return nil
}

func tagKey(rawKey []byte) (string, error) {
	if hasByte(rawKey, '\\') {
		decoded, err := unquoteJSONString(rawKey)
		if err != nil {
			return "", err
		}
		return foldedTagKey(decoded), nil
	}
	return foldedTagKey(string(rawKey[1 : len(rawKey)-1])), nil
}

func foldedTagKey(name string) string {
	switch {
	case strings.EqualFold(name, "id"):
		return "id"
	case strings.EqualFold(name, "name"):
		return "name"
	case strings.EqualFold(name, "value"):
		return "value"
	default:
		return ""
	}
}

type assetResponse struct {
	ID               string                 `json:"id"`
	Name             string                 `json:"originalFileName"`
	MIME             string                 `json:"originalMimeType"`
	Kind             string                 `json:"type"`
	Checksum         string                 `json:"checksum"`
	TakenAt          time.Time              `json:"fileCreatedAt"`
	FileModifiedAt   time.Time              `json:"fileModifiedAt"`
	LivePhotoVideoID string                 `json:"livePhotoVideoId"`
	OriginalPath     string                 `json:"originalPath"`
	LibraryID        optionalNullableString `json:"libraryId"`
	Visibility       string                 `json:"visibility"`
	Favorite         optionalBool           `json:"isFavorite"`
	Archived         optionalBool           `json:"isArchived"`
	Tags             optionalTagSlice       `json:"tags"`
	Offline          optionalBool           `json:"isOffline"`
	Trashed          optionalBool           `json:"isTrashed"`
	Exif             optionalExifInfo       `json:"exifInfo"`
}

func isBase64SHA1(s string) bool {
	significant := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			continue
		}
		if significant == 27 {
			if c != '=' {
				return false
			}
		} else if significant < 27 {
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '+' && c != '/' {
				return false
			}
		} else {
			return false
		}
		significant++
	}
	return significant == 28
}

const (
	assetKeyUnknown = iota
	assetKeyID
	assetKeyType
	assetKeyName
	assetKeyMIME
	assetKeyChecksum
	assetKeyLibraryID
	assetKeyVisibility
	assetKeyOffline
	assetKeyTrashed
	assetKeyOriginalPath
	assetKeyExif
	assetKeyCreated
	assetKeyModified
	assetKeyLivePhoto
	assetKeyTags
	assetKeyFavorite
	assetKeyArchived
)

func assetResponseKey(rawKey []byte) int {
	if !hasByte(rawKey, '\\') {
		switch len(rawKey) {
		case len(`"id"`):
			if rawTokenIs(rawKey, `"id"`) {
				return assetKeyID
			}
		case len(`"type"`):
			switch {
			case rawTokenIs(rawKey, `"type"`):
				return assetKeyType
			case rawTokenIs(rawKey, `"tags"`):
				return assetKeyTags
			}
		case len(`"checksum"`):
			switch {
			case rawTokenIs(rawKey, `"checksum"`):
				return assetKeyChecksum
			case rawTokenIs(rawKey, `"exifInfo"`):
				return assetKeyExif
			}
		case len(`"libraryId"`):
			switch {
			case rawTokenIs(rawKey, `"libraryId"`):
				return assetKeyLibraryID
			case rawTokenIs(rawKey, `"isOffline"`):
				return assetKeyOffline
			case rawTokenIs(rawKey, `"isTrashed"`):
				return assetKeyTrashed
			}
		case len(`"visibility"`):
			switch {
			case rawTokenIs(rawKey, `"visibility"`):
				return assetKeyVisibility
			case rawTokenIs(rawKey, `"isFavorite"`):
				return assetKeyFavorite
			case rawTokenIs(rawKey, `"isArchived"`):
				return assetKeyArchived
			}
		case len(`"originalPath"`):
			if rawTokenIs(rawKey, `"originalPath"`) {
				return assetKeyOriginalPath
			}
		case len(`"fileCreatedAt"`):
			if rawTokenIs(rawKey, `"fileCreatedAt"`) {
				return assetKeyCreated
			}
		case len(`"fileModifiedAt"`):
			if rawTokenIs(rawKey, `"fileModifiedAt"`) {
				return assetKeyModified
			}
		case len(`"livePhotoVideoId"`):
			switch {
			case rawTokenIs(rawKey, `"livePhotoVideoId"`):
				return assetKeyLivePhoto
			case rawTokenIs(rawKey, `"originalFileName"`):
				return assetKeyName
			case rawTokenIs(rawKey, `"originalMimeType"`):
				return assetKeyMIME
			}
		}
		return foldedAssetResponseKey(string(rawKey[1 : len(rawKey)-1]))
	}
	decoded, err := unquoteJSONString(rawKey)
	if err != nil {
		return assetKeyUnknown
	}
	switch decoded {
	case "id":
		return assetKeyID
	case "type":
		return assetKeyType
	case "originalFileName":
		return assetKeyName
	case "originalMimeType":
		return assetKeyMIME
	case "checksum":
		return assetKeyChecksum
	case "libraryId":
		return assetKeyLibraryID
	case "visibility":
		return assetKeyVisibility
	case "isOffline":
		return assetKeyOffline
	case "isTrashed":
		return assetKeyTrashed
	case "originalPath":
		return assetKeyOriginalPath
	case "exifInfo":
		return assetKeyExif
	case "fileCreatedAt":
		return assetKeyCreated
	case "fileModifiedAt":
		return assetKeyModified
	case "livePhotoVideoId":
		return assetKeyLivePhoto
	case "tags":
		return assetKeyTags
	case "isFavorite":
		return assetKeyFavorite
	case "isArchived":
		return assetKeyArchived
	default:
		return foldedAssetResponseKey(decoded)
	}
}

func foldedAssetResponseKey(name string) int {
	switch len(name) {
	case 2:
		if strings.EqualFold(name, "id") {
			return assetKeyID
		}
	case 4:
		switch {
		case strings.EqualFold(name, "type"):
			return assetKeyType
		case strings.EqualFold(name, "tags"):
			return assetKeyTags
		}
	case 8:
		switch {
		case strings.EqualFold(name, "checksum"):
			return assetKeyChecksum
		case strings.EqualFold(name, "exifInfo"):
			return assetKeyExif
		}
	case 9:
		switch {
		case strings.EqualFold(name, "libraryId"):
			return assetKeyLibraryID
		case strings.EqualFold(name, "isOffline"):
			return assetKeyOffline
		case strings.EqualFold(name, "isTrashed"):
			return assetKeyTrashed
		}
	case 10:
		switch {
		case strings.EqualFold(name, "visibility"):
			return assetKeyVisibility
		case strings.EqualFold(name, "isFavorite"):
			return assetKeyFavorite
		case strings.EqualFold(name, "isArchived"):
			return assetKeyArchived
		}
	case 12:
		if strings.EqualFold(name, "originalPath") {
			return assetKeyOriginalPath
		}
	case 13:
		if strings.EqualFold(name, "fileCreatedAt") {
			return assetKeyCreated
		}
	case 14:
		if strings.EqualFold(name, "fileModifiedAt") {
			return assetKeyModified
		}
	case 16:
		switch {
		case strings.EqualFold(name, "livePhotoVideoId"):
			return assetKeyLivePhoto
		case strings.EqualFold(name, "originalFileName"):
			return assetKeyName
		case strings.EqualFold(name, "originalMimeType"):
			return assetKeyMIME
		}
	}
	return assetKeyUnknown
}

func jsonObjectKey(rawKey []byte, target string) bool {
	if len(rawKey) < 2 {
		return false
	}
	if !hasByte(rawKey, '\\') {
		name := rawKey[1 : len(rawKey)-1]
		return string(name) == target || strings.EqualFold(string(name), target)
	}
	decoded, err := unquoteJSONString(rawKey)
	return err == nil && strings.EqualFold(decoded, target)
}

func parseRequiredIntPrefix(data []byte, n *requiredInt) (int, error) {
	if len(data) >= 4 && string(data[:4]) == "null" {
		n.present = false
		n.value = 0
		return 4, nil
	}
	if len(data) == 0 || (data[0] != '-' && (data[0] < '0' || data[0] > '9')) {
		return 0, errInvalidJSONType
	}
	length, err := scanJSONNumber(data)
	if err != nil {
		return 0, err
	}
	value, err := parseJSONInt64(data[:length])
	if err != nil || int64(int(value)) != value {
		return 0, errInvalidJSONType
	}
	n.present = true
	n.value = int(value)
	return length, nil
}

func parseRequiredNullableStringPrefix(data []byte, s *requiredNullableString, cache *jsonStringCache) (int, error) {
	if len(data) >= 4 && string(data[:4]) == "null" {
		s.present = true
		s.null = true
		s.invalid = false
		s.value = ""
		return 4, nil
	}
	if len(data) == 0 || data[0] != '"' {
		n, err := skipJSONValue(data)
		if err != nil {
			return 0, errInvalidJSONType
		}
		s.present = true
		s.null = false
		s.invalid = true
		s.value = ""
		return n, nil
	}
	value, n, err := decodeJSONString(data, cache)
	if err != nil {
		return 0, errInvalidJSONType
	}
	s.present = true
	s.null = false
	s.invalid = false
	s.value = value
	return n, nil
}

func parseRequiredAssetSlicePrefix(data []byte, s *requiredAssetSlice, cache *jsonStringCache, countHint int) (int, error) {
	if len(data) >= 4 && string(data[:4]) == "null" {
		s.present = false
		s.values = nil
		s.err = nil
		return 4, nil
	}
	if len(data) == 0 || data[0] != '[' {
		return 0, errInvalidJSONType
	}
	if countHint < 0 {
		countHint = 0
	}
	if countHint > 250 {
		countHint = 250
	}
	values := make([]bridge.Asset, 0, countHint)
	array, err := startJSONArray(data, 0)
	if err != nil {
		return 0, errInvalidJSONType
	}
	var seen map[string]bool
	firstID := ""
	var conversionErr error
	for {
		itemStart, done, err := array.next()
		if err != nil {
			return 0, errInvalidJSONType
		}
		if done {
			break
		}
		var n int
		if conversionErr != nil {
			n, err = skipJSONValue(data[itemStart:])
			if err != nil {
				return 0, errInvalidJSONType
			}
		} else {
			var item assetResponse
			if len(data)-itemStart >= 4 && string(data[itemStart:itemStart+4]) == "null" {
				n = 4
			} else {
				n, err = item.unmarshalJSONPrefix(data[itemStart:], cache)
				if err != nil {
					return 0, errInvalidJSONType
				}
			}
			asset, assetErr := item.asset()
			switch {
			case assetErr != nil:
				conversionErr = assetErr
			case len(values) == 0:
				firstID = asset.ID
				values = append(values, asset)
			default:
				if seen == nil {
					seen = make(map[string]bool, countHint)
					seen[firstID] = true
				}
				if seen[asset.ID] {
					conversionErr = &bridge.Error{Code: bridge.Protocol}
				} else {
					seen[asset.ID] = true
					values = append(values, asset)
				}
			}
		}
		if err := array.endValue(itemStart, n); err != nil {
			return 0, errInvalidJSONType
		}
	}
	s.present = true
	s.values = values
	s.err = conversionErr
	if conversionErr != nil {
		s.values = nil
	}
	return array.i, nil
}

func parseMetadataAssetsPrefix(data []byte, a *metadataAssetsResponse, cache *jsonStringCache) (int, error) {
	i := skipJSONSpace(data, 0)
	if len(data)-i >= 4 && string(data[i:i+4]) == "null" {
		*a = metadataAssetsResponse{}
		return i + 4, nil
	}
	object, err := startJSONObject(data, i)
	if err != nil {
		return 0, errInvalidJSONType
	}
	for {
		rawKey, value, done, err := object.next()
		if err != nil {
			return 0, errInvalidJSONType
		}
		if done {
			return object.i, nil
		}
		var n int
		switch {
		case jsonObjectKey(rawKey, "count"):
			n, err = parseRequiredIntPrefix(data[value:], &a.Count)
		case jsonObjectKey(rawKey, "items"):
			countHint := a.Count.value
			if !a.Count.present {
				countHint = 0
			}
			n, err = parseRequiredAssetSlicePrefix(data[value:], &a.Items, cache, countHint)
		case jsonObjectKey(rawKey, "nextPage"):
			n, err = parseRequiredNullableStringPrefix(data[value:], &a.NextPage, cache)
		default:
			n, err = skipJSONValue(data[value:])
		}
		if err != nil {
			return 0, err
		}
		if err := object.endValue(value, n); err != nil {
			return 0, errInvalidJSONType
		}
	}
}

func decodeMetadataSearchResponse(data []byte, response *metadataSearchResponse) error {
	data = trimJSONSpace(data)
	cache := jsonStringCachePool.Get().(*jsonStringCache)
	defer jsonStringCachePool.Put(cache)
	object, err := startJSONObject(data, 0)
	if err != nil {
		return errInvalidJSONType
	}
	for {
		rawKey, value, done, err := object.next()
		if err != nil {
			return errInvalidJSONType
		}
		if done {
			break
		}
		var n int
		if jsonObjectKey(rawKey, "assets") {
			n, err = parseMetadataAssetsPrefix(data[value:], &response.Assets, cache)
		} else {
			n, err = skipJSONValue(data[value:])
		}
		if err != nil {
			return err
		}
		if err := object.endValue(value, n); err != nil {
			return errInvalidJSONType
		}
	}
	if skipJSONSpace(data, object.i) != len(data) {
		return errInvalidJSONType
	}
	return nil
}

func (a *assetResponse) UnmarshalJSON(data []byte) error {
	data = trimJSONSpace(data)
	if isJSONNull(data) {
		return nil
	}
	cache := jsonStringCachePool.Get().(*jsonStringCache)
	defer jsonStringCachePool.Put(cache)
	n, err := a.unmarshalJSONPrefix(data, cache)
	if err != nil || skipJSONSpace(data, n) != len(data) {
		return errInvalidJSONType
	}
	return nil
}

func (a *assetResponse) unmarshalJSONPrefix(data []byte, cache *jsonStringCache) (int, error) {
	object, err := startJSONObject(data, 0)
	if err != nil {
		return 0, errInvalidJSONType
	}
	for {
		rawKey, offset, done, err := object.next()
		if err != nil {
			return 0, errInvalidJSONType
		}
		if done {
			return object.i, nil
		}
		key := assetResponseKey(rawKey)
		var text string
		var parsed time.Time
		var null bool
		var n int
		switch key {
		case assetKeyID, assetKeyType, assetKeyName, assetKeyMIME, assetKeyChecksum,
			assetKeyVisibility, assetKeyOriginalPath, assetKeyLivePhoto:
			text, n, null, err = parseJSONStringValue(data[offset:], cache)
			if err == nil && !null {
				switch key {
				case assetKeyID:
					a.ID = text
				case assetKeyType:
					a.Kind = text
				case assetKeyName:
					a.Name = text
				case assetKeyMIME:
					a.MIME = text
				case assetKeyChecksum:
					a.Checksum = text
				case assetKeyVisibility:
					a.Visibility = text
				case assetKeyOriginalPath:
					a.OriginalPath = text
				default:
					a.LivePhotoVideoID = text
				}
			}
		case assetKeyCreated, assetKeyModified:
			parsed, n, null, err = parseJSONTimeValue(data[offset:])
			if err == nil && !null {
				if key == assetKeyCreated {
					a.TakenAt = parsed
				} else {
					a.FileModifiedAt = parsed
				}
			}
		case assetKeyLibraryID, assetKeyFavorite, assetKeyArchived, assetKeyTags,
			assetKeyOffline, assetKeyTrashed, assetKeyExif:
			n, err = skipJSONValue(data[offset:])
			if err == nil {
				rawValue := data[offset : offset+n]
				switch key {
				case assetKeyLibraryID:
					err = a.LibraryID.unmarshalJSON(rawValue, cache)
				case assetKeyFavorite:
					err = a.Favorite.UnmarshalJSON(rawValue)
				case assetKeyArchived:
					err = a.Archived.UnmarshalJSON(rawValue)
				case assetKeyTags:
					err = a.Tags.unmarshalJSON(rawValue, cache)
				case assetKeyOffline:
					err = a.Offline.UnmarshalJSON(rawValue)
				case assetKeyTrashed:
					err = a.Trashed.UnmarshalJSON(rawValue)
				default:
					err = a.Exif.UnmarshalJSON(rawValue)
				}
			}
		default:
			n, err = skipJSONValue(data[offset:])
		}
		if err != nil {
			return 0, errInvalidJSONType
		}
		if err := object.endValue(offset, n); err != nil {
			return 0, errInvalidJSONType
		}
	}
}

func (a *assetResponse) asset() (bridge.Asset, error) {
	if !isUUIDv4(a.ID) || a.Name == "" || !a.Offline.present || a.Offline.null || !a.Trashed.present || a.Trashed.null {
		return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
	}
	reason := ""
	switch a.Visibility {
	case "timeline", "archive":
	case "hidden", "locked":
		reason = a.Visibility
	default:
		return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
	}
	if a.Trashed.value {
		reason = "trashed"
	} else if a.Offline.value {
		reason = "offline"
	}
	switch a.Kind {
	case "IMAGE", "VIDEO":
	case "AUDIO", "OTHER":
		reason = "unsupported_type"
	default:
		return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
	}
	sha1 := ""
	if a.LibraryID.present {
		if a.LibraryID.invalid {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
		if !a.LibraryID.null {
			if !isUUIDv4(a.LibraryID.value) {
				return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
			}
		} else {
			if !isBase64SHA1(a.Checksum) {
				return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
			}
			sha1 = a.Checksum
		}
	}
	livePhotoID := ""
	if a.LivePhotoVideoID != "" {
		// A malformed or self-referential link is a contract violation, never a
		// guess. Only a still owns a companion; a link on any other media kind
		// is ignored rather than acting on it.
		if a.LivePhotoVideoID == a.ID || !isUUIDv4(a.LivePhotoVideoID) {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
		if a.Kind == "IMAGE" {
			livePhotoID = a.LivePhotoVideoID
		}
	}
	size := int64(-1)
	if a.Exif.sizePresent {
		size = a.Exif.size
		if size < 0 {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
	}
	archived := a.Visibility == "archive"
	if a.Archived.present && !a.Archived.null && a.Archived.value {
		archived = true
	}
	// The pinned contract makes tags optional. Absence is unknown provenance,
	// never an authoritative empty list; a present array (including []) is.
	var tags []bridge.Tag
	if a.Tags.present {
		if a.Tags.null || a.Tags.invalid {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
		for _, tag := range a.Tags.values {
			if !isUUIDv4(tag.ID) {
				return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
			}
		}
		tags = a.Tags.values
	}
	var favorite *bool
	if a.Favorite.present && !a.Favorite.null {
		value := a.Favorite.value
		favorite = &value
	}
	return bridge.Asset{
		ID: a.ID, Name: a.Name, MIME: a.MIME, Kind: a.Kind, Size: size,
		SHA1: sha1, TakenAt: a.TakenAt, FileModifiedAt: a.FileModifiedAt,
		LivePhotoVideo: a.Kind == "VIDEO" && a.Visibility == "hidden", LivePhotoID: livePhotoID,
		Favorite: favorite, Archived: archived, Tags: tags,
		ExcludedReason: reason, OriginalPath: a.OriginalPath,
	}, nil
}
