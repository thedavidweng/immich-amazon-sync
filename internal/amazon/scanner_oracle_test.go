package amazon

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"testing"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

type oracleFavoriteSettingsFields struct {
	Favorite *bool `json:"favorite"`
}

type oracleFavoriteSettingsEnvelope struct {
	Settings *oracleFavoriteSettingsFields `json:"settings,case:ignore"`
}

func oracleParseFavoriteSettings(raw string) (settings, field, value bool, err error) {
	var envelope oracleFavoriteSettingsEnvelope
	err = jsonv2.Unmarshal([]byte(raw), &envelope, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true),
		json.MatchCaseSensitiveDelimiter(true), json.MergeWithLegacySemantics(true))
	if err != nil {
		return false, false, false, err
	}
	if envelope.Settings == nil {
		return false, false, false, nil
	}
	if envelope.Settings.Favorite == nil {
		return true, false, false, nil
	}
	return true, true, *envelope.Settings.Favorite, nil
}

func TestScanNodeRawFavoriteMatchesReflectionOracle(t *testing.T) {
	settingValues := []string{
		`null`, `{}`, `{"favorite":true}`, `{"favorite":false}`, `{"favorite":null}`,
		`{"favorite":1}`, `{"favorite":"true"}`, `{"favorite":{"x":1}}`, `{"favorite":[true]}`,
		`{"Favorite":true}`, `{"hidden":false}`, `{"favorite":true,"favorite":false}`,
		`{"favorite":null,"favorite":true}`, `true`, `[]`, `[{"favorite":true}]`, `"x"`,
	}
	keys := []string{`"settings"`, `"Settings"`, `"set\u0074ings"`, `"set_tings"`, `"other"`}
	prefixes := []string{"", `"x":1,`, `"x":{"settings":{"favorite":true}},`}
	suffixes := []string{"", `,"x":[1,{"y":2}]`}
	count := 0
	for _, prefix := range prefixes {
		for _, suffix := range suffixes {
			for _, key := range keys {
				for _, first := range settingValues {
					for _, second := range append([]string{""}, settingValues...) {
						entry := key + `:` + first
						if second != "" {
							entry += `,` + key + `:` + second
						}
						raw := `{` + prefix + entry + suffix + `}`
						gotSettings, gotField, gotValue, gotErr := parseFavoriteSettings(&aphotos.Node{Raw: json.RawMessage(raw)})
						wantSettings, wantField, wantValue, wantErr := oracleParseFavoriteSettings(raw)
						if (gotErr != nil) != (wantErr != nil) || gotSettings != wantSettings || gotField != wantField || gotValue != wantValue {
							t.Fatalf("%s: got %v %v %v %v, want %v %v %v %v", raw, gotSettings, gotField, gotValue, gotErr, wantSettings, wantField, wantValue, wantErr)
						}
						count++
					}
				}
			}
		}
	}
	if count == 0 {
		t.Fatal("no cases")
	}
}
