package immich

import (
	"encoding/base64"
	"encoding/json"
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
	if !uuid.MatchString(a.ID) || a.Count == nil || *a.Count < 0 {
		return bridge.Album{}, &bridge.Error{Code: bridge.Protocol}
	}
	return bridge.Album{ID: a.ID, Name: a.Name, Count: *a.Count}, nil
}

type tagResponse struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

type assetResponse struct {
	ID               string          `json:"id"`
	Name             string          `json:"originalFileName"`
	MIME             string          `json:"originalMimeType"`
	Kind             string          `json:"type"`
	Checksum         string          `json:"checksum"`
	TakenAt          time.Time       `json:"fileCreatedAt"`
	FileModifiedAt   time.Time       `json:"fileModifiedAt"`
	LivePhotoVideoID string          `json:"livePhotoVideoId"`
	OriginalPath     string          `json:"originalPath"`
	LibraryID        json.RawMessage `json:"libraryId"`
	Visibility       string          `json:"visibility"`
	Favorite         *bool           `json:"isFavorite"`
	Archived         *bool           `json:"isArchived"`
	Tags             json.RawMessage `json:"tags"`
	Offline          *bool           `json:"isOffline"`
	Trashed          *bool           `json:"isTrashed"`
	Exif             *struct {
		Size *int64 `json:"fileSizeInByte"`
	} `json:"exifInfo"`
}

func (a assetResponse) asset() (bridge.Asset, error) {
	if !uuid.MatchString(a.ID) || a.Name == "" || a.Offline == nil || a.Trashed == nil {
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
	if *a.Trashed {
		reason = "trashed"
	} else if *a.Offline {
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
	if len(a.LibraryID) != 0 {
		var library *string
		if err := json.Unmarshal(a.LibraryID, &library); err != nil {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
		if library != nil {
			if !uuid.MatchString(*library) {
				return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
			}
		} else {
			checksum, err := base64.StdEncoding.DecodeString(a.Checksum)
			if err != nil || len(checksum) != 20 {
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
		if a.LivePhotoVideoID == a.ID || !uuid.MatchString(a.LivePhotoVideoID) {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
		if a.Kind == "IMAGE" {
			livePhotoID = a.LivePhotoVideoID
		}
	}
	size := int64(-1)
	if a.Exif != nil && a.Exif.Size != nil {
		size = *a.Exif.Size
		if size < 0 {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
	}
	archived := a.Visibility == "archive"
	if a.Archived != nil && *a.Archived {
		archived = true
	}
	// The pinned contract makes tags optional. Absence is unknown provenance,
	// never an authoritative empty list; a present array (including []) is.
	var tags []bridge.Tag
	if len(a.Tags) != 0 {
		var raw []tagResponse
		if string(a.Tags) == "null" || json.Unmarshal(a.Tags, &raw) != nil {
			return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
		}
		tags = make([]bridge.Tag, 0, len(raw))
		for _, tag := range raw {
			if !uuid.MatchString(tag.ID) {
				return bridge.Asset{}, &bridge.Error{Code: bridge.Protocol}
			}
			tags = append(tags, bridge.Tag{ID: tag.ID, Name: tag.Name, Value: tag.Value})
		}
	}
	return bridge.Asset{
		ID: a.ID, Name: a.Name, MIME: a.MIME, Kind: a.Kind, Size: size,
		SHA1: sha1, TakenAt: a.TakenAt, FileModifiedAt: a.FileModifiedAt,
		LivePhotoVideo: a.Kind == "VIDEO" && a.Visibility == "hidden", LivePhotoID: livePhotoID,
		Favorite: a.Favorite, Archived: archived, Tags: tags,
		ExcludedReason: reason, OriginalPath: a.OriginalPath,
	}, nil
}
