package immich

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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

var errInvalidJSONType = errors.New("invalid_json_type")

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
	if len(data) == 0 || data[0] != '{' {
		return errInvalidJSONType
	}
	i := 1
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if data[i] == '}' {
			i++
			break
		}
		n, err := scanJSONString(data[i:])
		if err != nil {
			return errInvalidJSONType
		}
		rawKey := data[i : i+n]
		i += n
		key := ""
		switch {
		case rawTokenIs(rawKey, `"fileSizeInByte"`):
			key = "fileSizeInByte"
		case hasByte(rawKey, '\\'):
			decoded, err := unquoteJSONString(rawKey)
			if err != nil {
				return errInvalidJSONType
			}
			if strings.EqualFold(decoded, "fileSizeInByte") {
				key = "fileSizeInByte"
			}
		default:
			if strings.EqualFold(string(rawKey[1:len(rawKey)-1]), "fileSizeInByte") {
				key = "fileSizeInByte"
			}
		}
		i = skipJSONSpace(data, i)
		if i >= len(data) || data[i] != ':' {
			return errInvalidJSONType
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if key == "fileSizeInByte" {
			if len(data)-i >= 4 && isJSONNull(data[i:i+4]) {
				e.sizePresent = false
				e.size = 0
				i += 4
			} else {
				n, err := skipJSONValue(data[i:])
				if err != nil {
					return errInvalidJSONType
				}
				size, err := parseJSONInt64(data[i : i+n])
				if err != nil {
					return errInvalidJSONType
				}
				e.size = size
				e.sizePresent = true
				i += n
			}
		} else {
			n, err := skipJSONValue(data[i:])
			if err != nil {
				return errInvalidJSONType
			}
			i += n
		}
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if data[i] == ',' {
			i++
			i = skipJSONSpace(data, i)
			if i >= len(data) || data[i] == '}' || data[i] == ']' {
				return errInvalidJSONType
			}
			continue
		}
		if data[i] == '}' {
			i++
			break
		}
		return errInvalidJSONType
	}
	if skipJSONSpace(data, i) != len(data) {
		return errInvalidJSONType
	}
	return nil
}

func parseJSONInt64(data []byte) (int64, error) {
	if len(data) == 0 {
		return 0, errInvalidJSONType
	}
	negative := data[0] == '-'
	i := 0
	if negative {
		i = 1
	}
	if i == len(data) {
		return 0, errInvalidJSONType
	}
	limit := uint64(1<<63 - 1)
	if negative {
		limit++
	}
	var n uint64
	for ; i < len(data); i++ {
		c := data[i]
		if c < '0' || c > '9' {
			return 0, errInvalidJSONType
		}
		digit := uint64(c - '0')
		if n > (limit-digit)/10 {
			return 0, errInvalidJSONType
		}
		n = n*10 + digit
	}
	if !negative {
		return int64(n), nil
	}
	if n == uint64(1<<63) {
		return -1 << 63, nil
	}
	return -int64(n), nil
}

type requiredInt struct {
	present bool
	value   int
}

type requiredAssetSlice struct {
	present bool
	values  []assetResponse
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
	i := 1
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if data[i] == ']' {
			i++
			break
		}
		if data[i] != '{' {
			s.invalid = true
			s.values = nil
			return nil
		}
		i++
		var tag bridge.Tag
		for {
			i = skipJSONSpace(data, i)
			if i >= len(data) {
				return errInvalidJSONType
			}
			if data[i] == '}' {
				i++
				break
			}
			n, err := scanJSONString(data[i:])
			if err != nil {
				return errInvalidJSONType
			}
			rawKey := data[i : i+n]
			i += n
			key := ""
			switch {
			case rawTokenIs(rawKey, `"id"`):
				key = "id"
			case rawTokenIs(rawKey, `"name"`):
				key = "name"
			case rawTokenIs(rawKey, `"value"`):
				key = "value"
			case hasByte(rawKey, '\\'):
				decoded, err := unquoteJSONString(rawKey)
				if err != nil {
					return errInvalidJSONType
				}
				key = foldedTagKey(decoded)
			default:
				key = foldedTagKey(string(rawKey[1 : len(rawKey)-1]))
			}
			i = skipJSONSpace(data, i)
			if i >= len(data) || data[i] != ':' {
				return errInvalidJSONType
			}
			i = skipJSONSpace(data, i+1)
			if i >= len(data) {
				return errInvalidJSONType
			}
			if key == "id" || key == "name" || key == "value" {
				if len(data)-i >= 4 && isJSONNull(data[i:i+4]) {
					i += 4
				} else if data[i] != '"' {
					s.invalid = true
					s.values = nil
					return nil
				} else {
					decoded, n, err := decodeJSONString(data[i:], cache)
					if err != nil {
						return errInvalidJSONType
					}
					i += n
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
				n, err := skipJSONValue(data[i:])
				if err != nil {
					return errInvalidJSONType
				}
				i += n
			}
			i = skipJSONSpace(data, i)
			if i >= len(data) {
				return errInvalidJSONType
			}
			if data[i] == ',' {
				i++
				i = skipJSONSpace(data, i)
				if i >= len(data) || data[i] == '}' || data[i] == ']' {
					return errInvalidJSONType
				}
				continue
			}
			if data[i] == '}' {
				i++
				break
			}
			return errInvalidJSONType
		}
		values = append(values, tag)
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if data[i] == ',' {
			i++
			i = skipJSONSpace(data, i)
			if i >= len(data) || data[i] == '}' || data[i] == ']' {
				return errInvalidJSONType
			}
			continue
		}
		if data[i] == ']' {
			i++
			break
		}
		return errInvalidJSONType
	}
	if skipJSONSpace(data, i) != len(data) {
		return errInvalidJSONType
	}
	s.null = false
	s.invalid = false
	s.values = values
	return nil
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

type jsonStringCache [256]string

var jsonStringCachePool = sync.Pool{New: func() any { return new(jsonStringCache) }}

func decodeJSONString(data []byte, cache *jsonStringCache) (string, int, error) {
	n, err := scanJSONString(data)
	if err != nil {
		return "", 0, err
	}
	raw := data[:n]
	if !hasByte(raw, '\\') && utf8.Valid(raw[1:n-1]) {
		return internJSONString(cache, raw[1:n-1]), n, nil
	}
	value, err := unquoteJSONString(raw)
	if err != nil {
		return "", 0, err
	}
	return value, n, nil
}

func unquoteJSONString(raw []byte) (string, error) {
	var value string
	if err := jsonv2.Unmarshal(raw, &value, jsontext.AllowInvalidUTF8(true)); err != nil {
		return "", err
	}
	return value, nil
}

func internJSONString(cache *jsonStringCache, data []byte) string {
	if len(data) < 2 || len(data) > 256 {
		return string(data)
	}
	h := len(data)*33 + int(data[0]) + int(data[len(data)-1])
	i := h & 255
	if s := cache[i]; s == string(data) {
		return s
	}
	s := string(data)
	cache[i] = s
	return s
}

func scanJSONString(data []byte) (int, error) {
	if len(data) < 2 || data[0] != '"' {
		return 0, errInvalidJSONType
	}
	for i := 1; i < len(data); i++ {
		switch c := data[i]; {
		case c == '"':
			return i + 1, nil
		case c == '\\':
			i++
			if i >= len(data) {
				return 0, errInvalidJSONType
			}
			switch data[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if i+4 >= len(data) {
					return 0, errInvalidJSONType
				}
				for j := i + 1; j <= i+4; j++ {
					if !isHexDigit(data[j]) {
						return 0, errInvalidJSONType
					}
				}
				i += 4
			default:
				return 0, errInvalidJSONType
			}
		case c < 0x20:
			return 0, errInvalidJSONType
		}
	}
	return 0, errInvalidJSONType
}

func scanJSONNumber(data []byte) (int, error) {
	i := 0
	if i < len(data) && data[i] == '-' {
		i++
	}
	if i >= len(data) {
		return 0, errInvalidJSONType
	}
	if data[i] == '0' {
		i++
	} else if data[i] >= '1' && data[i] <= '9' {
		for i < len(data) && data[i] >= '0' && data[i] <= '9' {
			i++
		}
	} else {
		return 0, errInvalidJSONType
	}
	if i < len(data) && data[i] == '.' {
		i++
		if i >= len(data) || data[i] < '0' || data[i] > '9' {
			return 0, errInvalidJSONType
		}
		for i < len(data) && data[i] >= '0' && data[i] <= '9' {
			i++
		}
	}
	if i < len(data) && (data[i] == 'e' || data[i] == 'E') {
		i++
		if i < len(data) && (data[i] == '+' || data[i] == '-') {
			i++
		}
		if i >= len(data) || data[i] < '0' || data[i] > '9' {
			return 0, errInvalidJSONType
		}
		for i < len(data) && data[i] >= '0' && data[i] <= '9' {
			i++
		}
	}
	return i, nil
}

func consumeJSONLiteral(data []byte, literal string) (int, error) {
	if len(data) < len(literal) || string(data[:len(literal)]) != literal {
		return 0, errInvalidJSONType
	}
	return len(literal), nil
}

func skipJSONValue(data []byte) (int, error) {
	return skipJSONValueDepth(data, 0)
}

func skipJSONValueDepth(data []byte, depth int) (int, error) {
	if len(data) == 0 {
		return 0, errInvalidJSONType
	}
	switch data[0] {
	case '"':
		return scanJSONString(data)
	case 'n':
		return consumeJSONLiteral(data, "null")
	case 't':
		return consumeJSONLiteral(data, "true")
	case 'f':
		return consumeJSONLiteral(data, "false")
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return scanJSONNumber(data)
	case '[':
		if depth >= 10000 {
			return 0, errInvalidJSONType
		}
		i := skipJSONSpace(data, 1)
		if i < len(data) && data[i] == ']' {
			return i + 1, nil
		}
		for {
			if i >= len(data) {
				return 0, errInvalidJSONType
			}
			n, err := skipJSONValueDepth(data[i:], depth+1)
			if err != nil {
				return 0, err
			}
			i = skipJSONSpace(data, i+n)
			if i >= len(data) {
				return 0, errInvalidJSONType
			}
			if data[i] == ']' {
				return i + 1, nil
			}
			if data[i] != ',' {
				return 0, errInvalidJSONType
			}
			i = skipJSONSpace(data, i+1)
		}
	case '{':
		if depth >= 10000 {
			return 0, errInvalidJSONType
		}
		i := skipJSONSpace(data, 1)
		if i < len(data) && data[i] == '}' {
			return i + 1, nil
		}
		for {
			if i >= len(data) || data[i] != '"' {
				return 0, errInvalidJSONType
			}
			n, err := scanJSONString(data[i:])
			if err != nil {
				return 0, err
			}
			i = skipJSONSpace(data, i+n)
			if i >= len(data) || data[i] != ':' {
				return 0, errInvalidJSONType
			}
			i = skipJSONSpace(data, i+1)
			if i >= len(data) {
				return 0, errInvalidJSONType
			}
			n, err = skipJSONValueDepth(data[i:], depth+1)
			if err != nil {
				return 0, err
			}
			i = skipJSONSpace(data, i+n)
			if i >= len(data) {
				return 0, errInvalidJSONType
			}
			if data[i] == '}' {
				return i + 1, nil
			}
			if data[i] != ',' {
				return 0, errInvalidJSONType
			}
			i = skipJSONSpace(data, i+1)
		}
	default:
		return 0, errInvalidJSONType
	}
}

func trimJSONSpace(data []byte) []byte {
	for len(data) != 0 && isJSONSpace(data[0]) {
		data = data[1:]
	}
	for len(data) != 0 && isJSONSpace(data[len(data)-1]) {
		data = data[:len(data)-1]
	}
	return data
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) && isJSONSpace(data[i]) {
		i++
	}
	return i
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func rawTokenIs(data []byte, s string) bool {
	return string(data) == s
}

func hasByte(data []byte, c byte) bool {
	return bytes.IndexByte(data, c) >= 0
}

func isJSONNull(data []byte) bool {
	return string(data) == "null"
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

func parseJSONStringValue(data []byte, cache *jsonStringCache) (string, int, bool, error) {
	if len(data) >= 4 && isJSONNull(data[:4]) {
		return "", 4, true, nil
	}
	value, n, err := decodeJSONString(data, cache)
	if err != nil {
		return "", 0, false, errInvalidJSONType
	}
	return value, n, false, nil
}

func parseDec2(data []byte) int {
	if len(data) < 2 || data[0] < '0' || data[0] > '9' || data[1] < '0' || data[1] > '9' {
		return -1
	}
	return int(data[0]-'0')*10 + int(data[1]-'0')
}

func strictRFC3339(data []byte) bool {
	if len(data) <= len("2006-01-02T")+1 || data[len("2006-01-02T")+1] == ':' {
		return false
	}
	if len(data) > len("2006-01-02T15:04:05") && data[len("2006-01-02T15:04:05")] == ',' {
		return false
	}
	if data[len(data)-1] != 'Z' {
		if len(data) < len("+07:00") || parseDec2(data[len(data)-5:len(data)-3]) >= 24 ||
			parseDec2(data[len(data)-2:]) >= 60 {
			return false
		}
	}
	return true
}

func parseFixedDigits(data []byte, start, length int) (int, bool) {
	value := 0
	for i := start; i < start+length; i++ {
		if i >= len(data) || data[i] < '0' || data[i] > '9' {
			return 0, false
		}
		value = value*10 + int(data[i]-'0')
	}
	return value, true
}

func daysInMonth(year, month int) int {
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	default:
		return 0
	}
}

func parseFastRFC3339UTC(data []byte) (time.Time, bool) {
	if len(data) < len("2006-01-02T15:04:05Z") ||
		data[4] != '-' || data[7] != '-' || data[10] != 'T' || data[13] != ':' || data[16] != ':' {
		return time.Time{}, false
	}
	year, ok := parseFixedDigits(data, 0, 4)
	if !ok {
		return time.Time{}, false
	}
	month, ok := parseFixedDigits(data, 5, 2)
	if !ok {
		return time.Time{}, false
	}
	day, ok := parseFixedDigits(data, 8, 2)
	if !ok {
		return time.Time{}, false
	}
	hour, ok := parseFixedDigits(data, 11, 2)
	if !ok {
		return time.Time{}, false
	}
	minute, ok := parseFixedDigits(data, 14, 2)
	if !ok {
		return time.Time{}, false
	}
	second, ok := parseFixedDigits(data, 17, 2)
	if !ok {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 || day > daysInMonth(year, month) || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	i := len("2006-01-02T15:04:05")
	nanosecond := 0
	if i < len(data) && data[i] == '.' {
		i++
		digits := 0
		for i < len(data) && data[i] >= '0' && data[i] <= '9' {
			if digits < 9 {
				nanosecond = nanosecond*10 + int(data[i]-'0')
			}
			digits++
			i++
		}
		if digits == 0 {
			return time.Time{}, false
		}
		for digits < 9 {
			nanosecond *= 10
			digits++
		}
	}
	if i != len(data)-1 || data[i] != 'Z' {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, nanosecond, time.UTC), true
}

func parseJSONTimeValue(data []byte) (time.Time, int, bool, error) {
	if len(data) >= 4 && isJSONNull(data[:4]) {
		return time.Time{}, 4, true, nil
	}
	n, err := scanJSONString(data)
	if err != nil {
		return time.Time{}, 0, false, errInvalidJSONType
	}
	raw := data[:n]
	var text []byte
	if hasByte(raw, '\\') {
		decoded, err := unquoteJSONString(raw)
		if err != nil {
			return time.Time{}, 0, false, errInvalidJSONType
		}
		text = []byte(decoded)
	} else {
		text = raw[1 : n-1]
	}
	if value, ok := parseFastRFC3339UTC(text); ok {
		return value, n, false, nil
	}
	var value time.Time
	if err := value.UnmarshalText(text); err != nil || !strictRFC3339(text) {
		return time.Time{}, 0, false, errInvalidJSONType
	}
	return value, n, false, nil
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
	values := make([]assetResponse, 0, countHint)
	i := skipJSONSpace(data, 1)
	for {
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		if data[i] == ']' {
			s.present = true
			s.values = values
			return i + 1, nil
		}
		var item assetResponse
		var n int
		var err error
		if len(data)-i >= 4 && string(data[i:i+4]) == "null" {
			n = 4
		} else {
			n, err = item.unmarshalJSONPrefix(data[i:], cache)
			if err != nil {
				return 0, err
			}
		}
		values = append(values, item)
		i = skipJSONSpace(data, i+n)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		if data[i] == ']' {
			s.present = true
			s.values = values
			return i + 1, nil
		}
		if data[i] != ',' {
			return 0, errInvalidJSONType
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) || data[i] == ']' {
			return 0, errInvalidJSONType
		}
	}
}

func parseMetadataAssetsPrefix(data []byte, a *metadataAssetsResponse, cache *jsonStringCache) (int, error) {
	i := skipJSONSpace(data, 0)
	if len(data)-i >= 4 && string(data[i:i+4]) == "null" {
		*a = metadataAssetsResponse{}
		return i + 4, nil
	}
	if i >= len(data) || data[i] != '{' {
		return 0, errInvalidJSONType
	}
	i++
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		if data[i] == '}' {
			return i + 1, nil
		}
		n, err := scanJSONString(data[i:])
		if err != nil {
			return 0, errInvalidJSONType
		}
		rawKey := data[i : i+n]
		i = skipJSONSpace(data, i+n)
		if i >= len(data) || data[i] != ':' {
			return 0, errInvalidJSONType
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		switch {
		case jsonObjectKey(rawKey, "count"):
			n, err = parseRequiredIntPrefix(data[i:], &a.Count)
		case jsonObjectKey(rawKey, "items"):
			countHint := a.Count.value
			if !a.Count.present {
				countHint = 0
			}
			n, err = parseRequiredAssetSlicePrefix(data[i:], &a.Items, cache, countHint)
		case jsonObjectKey(rawKey, "nextPage"):
			n, err = parseRequiredNullableStringPrefix(data[i:], &a.NextPage, cache)
		default:
			n, err = skipJSONValue(data[i:])
		}
		if err != nil {
			return 0, errInvalidJSONType
		}
		i = skipJSONSpace(data, i+n)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		if data[i] == ',' {
			i++
			i = skipJSONSpace(data, i)
			if i >= len(data) || data[i] == '}' || data[i] == ']' {
				return 0, errInvalidJSONType
			}
			continue
		}
		if data[i] == '}' {
			return i + 1, nil
		}
		return 0, errInvalidJSONType
	}
}

func decodeMetadataSearchResponse(data []byte, response *metadataSearchResponse) error {
	data = trimJSONSpace(data)
	cache := jsonStringCachePool.Get().(*jsonStringCache)
	defer jsonStringCachePool.Put(cache)
	i := skipJSONSpace(data, 0)
	if i >= len(data) || data[i] != '{' {
		return errInvalidJSONType
	}
	i++
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if data[i] == '}' {
			i++
			break
		}
		n, err := scanJSONString(data[i:])
		if err != nil {
			return errInvalidJSONType
		}
		rawKey := data[i : i+n]
		i = skipJSONSpace(data, i+n)
		if i >= len(data) || data[i] != ':' {
			return errInvalidJSONType
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if jsonObjectKey(rawKey, "assets") {
			n, err = parseMetadataAssetsPrefix(data[i:], &response.Assets, cache)
		} else {
			n, err = skipJSONValue(data[i:])
		}
		if err != nil {
			return errInvalidJSONType
		}
		i = skipJSONSpace(data, i+n)
		if i >= len(data) {
			return errInvalidJSONType
		}
		if data[i] == ',' {
			i++
			i = skipJSONSpace(data, i)
			if i >= len(data) || data[i] == '}' || data[i] == ']' {
				return errInvalidJSONType
			}
			continue
		}
		if data[i] == '}' {
			i++
			break
		}
		return errInvalidJSONType
	}
	if skipJSONSpace(data, i) != len(data) {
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
	i := skipJSONSpace(data, 0)
	if i >= len(data) || data[i] != '{' {
		return 0, errInvalidJSONType
	}
	i++
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		if data[i] == '}' {
			return i + 1, nil
		}
		n, err := scanJSONString(data[i:])
		if err != nil {
			return 0, errInvalidJSONType
		}
		rawKey := data[i : i+n]
		key := assetResponseKey(rawKey)
		i += n
		i = skipJSONSpace(data, i)
		if i >= len(data) || data[i] != ':' {
			return 0, errInvalidJSONType
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		var value string
		var parsed time.Time
		var null bool
		switch key {
		case assetKeyID, assetKeyType, assetKeyName, assetKeyMIME, assetKeyChecksum,
			assetKeyVisibility, assetKeyOriginalPath, assetKeyLivePhoto:
			value, n, null, err = parseJSONStringValue(data[i:], cache)
			if err == nil {
				i += n
				if !null {
					switch key {
					case assetKeyID:
						a.ID = value
					case assetKeyType:
						a.Kind = value
					case assetKeyName:
						a.Name = value
					case assetKeyMIME:
						a.MIME = value
					case assetKeyChecksum:
						a.Checksum = value
					case assetKeyVisibility:
						a.Visibility = value
					case assetKeyOriginalPath:
						a.OriginalPath = value
					default:
						a.LivePhotoVideoID = value
					}
				}
			}
		case assetKeyCreated, assetKeyModified:
			parsed, n, null, err = parseJSONTimeValue(data[i:])
			if err == nil {
				i += n
				if !null {
					if key == assetKeyCreated {
						a.TakenAt = parsed
					} else {
						a.FileModifiedAt = parsed
					}
				}
			}
		case assetKeyLibraryID, assetKeyFavorite, assetKeyArchived, assetKeyTags,
			assetKeyOffline, assetKeyTrashed, assetKeyExif:
			n, err = skipJSONValue(data[i:])
			if err == nil {
				rawValue := data[i : i+n]
				i += n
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
			n, err = skipJSONValue(data[i:])
			if err == nil {
				i += n
			}
		}
		if err != nil {
			return 0, errInvalidJSONType
		}
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return 0, errInvalidJSONType
		}
		if data[i] == ',' {
			i++
			i = skipJSONSpace(data, i)
			if i >= len(data) || data[i] == '}' || data[i] == ']' {
				return 0, errInvalidJSONType
			}
			continue
		}
		if data[i] == '}' {
			return i + 1, nil
		}
		return 0, errInvalidJSONType
	}
}

func (a assetResponse) asset() (bridge.Asset, error) {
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
