// Package filter defines the validated per-account eligibility policy. It
// decides whether a discovered Asset may be uploaded. It never decides that
// media may be deleted or that a Membership may be removed.
package filter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

// Finite exclusion reasons. They are durable, reevaluable and never deletion
// evidence.
const (
	MediaType      = "media_type_excluded"
	RAW            = "raw_excluded"
	TooLarge       = "size_excluded"
	SizeUnknown    = "size_unknown"
	Archived       = "archived_excluded"
	Tag            = "tag_excluded"
	TagUnavailable = "tag_provenance_unavailable"
)

var reasons = []string{MediaType, RAW, TooLarge, SizeUnknown, Archived, Tag, TagUnavailable}

// IsReason reports whether code is a filter-managed exclusion reason.
func IsReason(code string) bool { return slices.Contains(reasons, code) }

// AllReasons returns the finite filter exclusion reasons.
func AllReasons() []string { return append([]string(nil), reasons...) }

// Policy is the effective per-account eligibility policy.
//
// MediaTypes defaults to images only, preserving the historical default.
// IncludeArchived defaults to true because archive was already eligible before
// filters existed; nil distinguishes "unset" from an explicit false.
type Policy struct {
	MediaTypes       []string `json:"media_types,omitempty"`
	MaxOriginalBytes int64    `json:"max_original_bytes,omitempty"`
	SkipRAW          bool     `json:"skip_raw,omitempty"`
	IncludeArchived  *bool    `json:"include_archived,omitempty"`
	ExcludedTags     []string `json:"excluded_tags,omitempty"`
}

func (p Policy) ArchivedIncluded() bool { return p.IncludeArchived == nil || *p.IncludeArchived }

// Normalize fills defaults and canonicalizes ordering so equivalent policies
// compare and fingerprint identically.
func (p Policy) Normalize() Policy {
	n := p
	if len(n.MediaTypes) == 0 {
		n.MediaTypes = []string{"image"}
	}
	types := make([]string, 0, len(n.MediaTypes))
	for _, media := range n.MediaTypes {
		types = append(types, strings.ToLower(strings.TrimSpace(media)))
	}
	slices.Sort(types)
	n.MediaTypes = slices.Compact(types)
	tags := make([]string, 0, len(p.ExcludedTags))
	for _, id := range p.ExcludedTags {
		tags = append(tags, strings.ToLower(strings.TrimSpace(id)))
	}
	slices.Sort(tags)
	n.ExcludedTags = slices.Compact(tags)
	included := p.ArchivedIncluded()
	n.IncludeArchived = &included
	return n
}

func (p Policy) Validate() error {
	if len(p.MediaTypes) == 0 {
		return errors.New("filter_media_type_invalid")
	}
	seen := map[string]bool{}
	for _, media := range p.MediaTypes {
		media = strings.ToLower(strings.TrimSpace(media))
		if (media != "image" && media != "video") || seen[media] {
			return errors.New("filter_media_type_invalid")
		}
		seen[media] = true
	}
	if p.MaxOriginalBytes < 0 {
		return errors.New("filter_max_original_bytes_invalid")
	}
	tags := map[string]bool{}
	for _, id := range p.ExcludedTags {
		if !stableID(id) || tags[id] {
			return errors.New("filter_excluded_tags_invalid")
		}
		tags[id] = true
	}
	return nil
}

var defaultMediaTypes = []string{"image"}

type fingerprintPolicy struct {
	MediaTypes       []string `json:"media_types,omitempty"`
	MaxOriginalBytes int64    `json:"max_original_bytes,omitempty"`
	SkipRAW          bool     `json:"skip_raw,omitempty"`
	IncludeArchived  bool     `json:"include_archived"`
	ExcludedTags     []string `json:"excluded_tags,omitempty"`
}

func canonicalStrings(values, fallback []string) []string {
	if len(values) == 0 {
		return fallback
	}
	canonical := true
	previous := ""
	for i, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized != value || i > 0 && previous >= normalized {
			canonical = false
			break
		}
		previous = normalized
	}
	if canonical {
		return values
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, strings.ToLower(strings.TrimSpace(value)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Fingerprint identifies the effective policy so the engine can requeue
// previously filtered Assets only when the rules actually change.
func (p Policy) Fingerprint() string {
	data, _ := json.Marshal(fingerprintPolicy{
		MediaTypes:       canonicalStrings(p.MediaTypes, defaultMediaTypes),
		MaxOriginalBytes: p.MaxOriginalBytes,
		SkipRAW:          p.SkipRAW,
		IncludeArchived:  p.ArchivedIncluded(),
		ExcludedTags:     canonicalStrings(p.ExcludedTags, nil),
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Exclude returns the first applicable finite exclusion reason, or "" when the
// Asset is eligible. Order is stable so counts do not drift between runs.
func (p Policy) Exclude(a bridge.Asset) string {
	return p.exclude(a, false)
}

// ExcludeCompanion applies the same policy to a Live Photo MOV companion. The
// companion is intrinsic to its still, so the standalone media-type rule never
// excludes it; every other finite reason still applies. Callers handle the
// companion's expected hidden visibility before asking.
func (p Policy) ExcludeCompanion(a bridge.Asset) string {
	return p.exclude(a, true)
}

func (p Policy) exclude(a bridge.Asset, companion bool) string {
	if a.ExcludedReason != "" {
		return ""
	}
	kind := mediaKind(a)
	if kind == "IMAGE" && !p.Includes("image") || kind == "VIDEO" && !companion && !p.Includes("video") {
		return MediaType
	}
	if p.SkipRAW && kind == "IMAGE" && isRAWExtension(a.Name) {
		return RAW
	}
	if !p.ArchivedIncluded() && a.Archived {
		return Archived
	}
	if p.MaxOriginalBytes > 0 {
		if a.Size < 0 {
			return SizeUnknown
		}
		if a.Size > p.MaxOriginalBytes {
			return TooLarge
		}
	}
	if len(p.ExcludedTags) > 0 {
		if a.Tags == nil {
			return TagUnavailable
		}
		for _, tag := range a.Tags {
			if _, found := slices.BinarySearch(p.ExcludedTags, tag.ID); found {
				return Tag
			}
		}
	}
	return ""
}

// Includes reports whether the normalized media type is included.
func (p Policy) Includes(media string) bool {
	for _, value := range p.MediaTypes {
		if value == media || strings.EqualFold(value, media) {
			return true
		}
	}
	return false
}

func mediaKind(a bridge.Asset) string {
	if a.Kind == "IMAGE" || a.Kind == "VIDEO" {
		return a.Kind
	}
	if kind := strings.ToUpper(a.Kind); kind != "" {
		return kind
	}
	switch {
	case strings.HasPrefix(a.MIME, "image/"):
		return "IMAGE"
	case strings.HasPrefix(a.MIME, "video/"):
		return "VIDEO"
	}
	return ""
}

// isRAWExtension matches the documented skip-RAW list against the lowercased
// original filename extension, never an assumed MIME type.
func isRAWExtension(name string) bool {
	extension := filepath.Ext(name)
	if len(extension) != 4 {
		return false
	}
	var lower [4]byte
	for i := 0; i < len(extension); i++ {
		c := extension[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	switch string(lower[:]) {
	case ".3fr", ".ari", ".arw", ".bay", ".cr2", ".cr3", ".crw", ".dcr", ".dng", ".erf",
		".fff", ".gpr", ".iiq", ".k25", ".kdc", ".mef", ".mos", ".mrw", ".nef", ".nrw",
		".orf", ".pef", ".raf", ".raw", ".rw2", ".rwl", ".sr2", ".srf", ".srw", ".x3f":
		return true
	}
	return false
}

// stableID accepts the UUID shape the pinned Immich TagResponseDto uses for
// stable tag identity. Anything else is rejected rather than matched loosely.
func stableID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return false
			}
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}
