package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		GoVersion      string `json:"go_version"`
		SchemaVersion  int    `json:"schema_version"`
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
		HeadlessEndpoints []string `json:"headless_endpoints"`
		CLISubcommands    []string `json:"cli_subcommands"`
		EnvVars           []string `json:"env_vars"`
	}
	decoder := json.NewDecoder(&first)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	var wantVersion string
	for _, line := range strings.Split(string(mod), "\n") {
		if v, ok := strings.CutPrefix(line, "go "); ok {
			wantVersion = strings.TrimSpace(v)
		}
	}
	if want := wantVersion; got.GoVersion != want || got.SchemaVersion != 1 || want == "" {
		t.Errorf("versions = %q/%d, want %s/1", got.GoVersion, got.SchemaVersion, want)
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
		{"headless endpoints", got.HeadlessEndpoints, []string{"/api-data/site.json", "/api-data/articles.json", "/api-data/articles/<slug>.json", "/api-data/pages.json", "/api-data/pages/<slug>.json"}},
		{"CLI subcommands", got.CLISubcommands, []string{"token create", "import", "export", "backup", "restore", "sites", "version", "help"}},
	} {
		if !slices.Equal(check.got, check.want) {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
	for _, key := range []string{"BASE_URL", "DB_PATH", "PORT", "LISTEN_ADDR", "BIND_ADDR", "PUBLIC_ONLY", "SYNC_API_PATH", "ADMIN_PASSWORD", "ALLOWED_HOSTS", "TRUSTED_PROXIES", "SORUS_AI", "AI_PROVIDER", "OPENAI_API_KEY"} {
		if !slices.Contains(got.EnvVars, key) {
			t.Errorf("missing environment variable %q", key)
		}
	}
	for _, key := range got.EnvVars {
		if strings.ContainsAny(key, " \t=") || key != strings.ToUpper(key) {
			t.Errorf("invalid environment variable name %q", key)
		}
	}
}
