package immich

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"sync"
	"time"
	"unicode/utf8"
)

var errInvalidJSONType = errors.New("invalid_json_type")

type jsonObjectIter struct {
	data []byte
	i    int
	done bool
}

func startJSONObject(data []byte, i int) (jsonObjectIter, error) {
	i = skipJSONSpace(data, i)
	if i >= len(data) || data[i] != '{' {
		return jsonObjectIter{}, errInvalidJSONType
	}
	return jsonObjectIter{data: data, i: i + 1}, nil
}

func (o *jsonObjectIter) next() ([]byte, int, bool, error) {
	if o.done {
		return nil, o.i, true, nil
	}
	i := skipJSONSpace(o.data, o.i)
	if i >= len(o.data) {
		return nil, 0, false, errInvalidJSONType
	}
	if o.data[i] == '}' {
		o.i = i + 1
		o.done = true
		return nil, o.i, true, nil
	}
	n, err := scanJSONString(o.data[i:])
	if err != nil {
		return nil, 0, false, errInvalidJSONType
	}
	rawKey := o.data[i : i+n]
	i = skipJSONSpace(o.data, i+n)
	if i >= len(o.data) || o.data[i] != ':' {
		return nil, 0, false, errInvalidJSONType
	}
	i = skipJSONSpace(o.data, i+1)
	if i >= len(o.data) {
		return nil, 0, false, errInvalidJSONType
	}
	o.i = i
	return rawKey, i, false, nil
}

func (o *jsonObjectIter) endValue(value, n int) error {
	i := skipJSONSpace(o.data, value+n)
	if i >= len(o.data) {
		return errInvalidJSONType
	}
	if o.data[i] == ',' {
		i = skipJSONSpace(o.data, i+1)
		if i >= len(o.data) || o.data[i] == '}' || o.data[i] == ']' {
			return errInvalidJSONType
		}
		o.i = i
		return nil
	}
	if o.data[i] != '}' {
		return errInvalidJSONType
	}
	o.i = i + 1
	o.done = true
	return nil
}

type jsonArrayIter struct {
	data []byte
	i    int
	done bool
}

func startJSONArray(data []byte, i int) (jsonArrayIter, error) {
	i = skipJSONSpace(data, i)
	if i >= len(data) || data[i] != '[' {
		return jsonArrayIter{}, errInvalidJSONType
	}
	return jsonArrayIter{data: data, i: i + 1}, nil
}

func (a *jsonArrayIter) next() (int, bool, error) {
	if a.done {
		return a.i, true, nil
	}
	i := skipJSONSpace(a.data, a.i)
	if i >= len(a.data) {
		return 0, false, errInvalidJSONType
	}
	if a.data[i] == ']' {
		a.i = i + 1
		a.done = true
		return a.i, true, nil
	}
	a.i = i
	return i, false, nil
}

func (a *jsonArrayIter) endValue(value, n int) error {
	i := skipJSONSpace(a.data, value+n)
	if i >= len(a.data) {
		return errInvalidJSONType
	}
	if a.data[i] == ',' {
		i = skipJSONSpace(a.data, i+1)
		if i >= len(a.data) || a.data[i] == '}' || a.data[i] == ']' {
			return errInvalidJSONType
		}
		a.i = i
		return nil
	}
	if a.data[i] != ']' {
		return errInvalidJSONType
	}
	a.i = i + 1
	a.done = true
	return nil
}

func equalFoldASCII(data []byte, target string) bool {
	if len(data) != len(target) {
		return false
	}
	for i, c := range data {
		t := target[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if t >= 'A' && t <= 'Z' {
			t += 'a' - 'A'
		}
		if c != t {
			return false
		}
	}
	return true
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
