package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"sorus/internal/article"
	"sorus/internal/markdown"
	"sorus/internal/theme"
)

func TestWriteContract(t *testing.T) {
	root := filepath.Join("..", "..")
	var first, second bytes.Buffer
	for _, out := range []*bytes.Buffer{&first, &second} {
		if err := writeContract(out, root); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) {
		t.Fatal("contract output is not deterministic")
	}
	var got struct {
		SchemaVersion  int `json:"schema_version"`
		StandardThemes []struct {
			ID      string            `json:"id"`
			Order   int               `json:"order"`
			Name    map[string]string `json:"name"`
			Default bool              `json:"default"`
		} `json:"standard_themes"`
		ReservedPageSlugs []string `json:"reserved_page_slugs"`
		CalloutTypes      []string `json:"callout_types"`
		GalleryAttrs      []string `json:"gallery_attrs"`
		GalleryLayouts    []string `json:"gallery_layouts"`
		GallerySorts      []string `json:"gallery_sorts"`
	}
	decoder := json.NewDecoder(&first)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != 1 {
		t.Errorf("schema version = %d, want 1", got.SchemaVersion)
	}
	themes := theme.Builtin.All()
	if len(got.StandardThemes) != len(themes) {
		t.Fatalf("standard themes = %d, want %d", len(got.StandardThemes), len(themes))
	}
	for i, th := range themes {
		m := got.StandardThemes[i]
		if m.ID != th.ID || m.Order != th.Order || m.Name["ja"] != th.Label("ja") || m.Name["en"] != th.Label("en") || m.Default != (th.ID == theme.Default) {
			t.Errorf("theme %s: %+v", th.ID, m)
		}
	}
	if len(got.ReservedPageSlugs) == 0 {
		t.Error("no reserved page slugs")
	}
	for _, slug := range got.ReservedPageSlugs {
		if !article.IsReservedPageSlug(slug) {
			t.Errorf("%q is not a reserved page slug", slug)
		}
	}
	for _, slug := range []string{"admin", "api-data", "en", ".well-known"} {
		if !slices.Contains(got.ReservedPageSlugs, slug) {
			t.Errorf("missing reserved slug %q", slug)
		}
	}
	for _, check := range []struct {
		name      string
		got, want []string
	}{
		{"callouts", got.CalloutTypes, markdown.CalloutTypes},
		{"gallery layouts", got.GalleryLayouts, markdown.GalleryLayouts},
		{"gallery attrs", got.GalleryAttrs, []string{"tag", "limit", "sort", "layout", "min_width", "year_filter", "year_pills"}},
		{"gallery sorts", got.GallerySorts, []string{"latest", "oldest", "random"}},
	} {
		if !slices.Equal(check.got, check.want) {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
}
