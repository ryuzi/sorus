// Command docs-contract prints, from the source checkout, the values that the official documentation site checks its pages against.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sorus/internal/markdown"
	"sorus/internal/theme"
)

type standardTheme struct {
	ID      string            `json:"id"`
	Order   int               `json:"order"`
	Name    map[string]string `json:"name"`
	Default bool              `json:"default"`
}

type contract struct {
	SchemaVersion     int             `json:"schema_version"`
	StandardThemes    []standardTheme `json:"standard_themes"`
	ReservedPageSlugs []string        `json:"reserved_page_slugs"`
	CalloutTypes      []string        `json:"callout_types"`
	GalleryAttrs      []string        `json:"gallery_attrs"`
	GalleryLayouts    []string        `json:"gallery_layouts"`
	GallerySorts      []string        `json:"gallery_sorts"`
}

func main() {
	if err := writeContract(os.Stdout, "."); err != nil {
		fmt.Fprintln(os.Stderr, "docs-contract:", err)
		os.Exit(1)
	}
}

func writeContract(out io.Writer, root string) error {
	// Read declarations that SORUS does not export. The command runs from the checkout root.
	parse := func(path string) (*ast.File, error) {
		return parser.ParseFile(token.NewFileSet(), filepath.Join(root, path), nil, parser.SkipObjectResolution)
	}
	articles, err := parse("internal/article/article.go")
	if err != nil {
		return err
	}
	gallery, err := parse("internal/markdown/gallery.go")
	if err != nil {
		return err
	}
	c := contract{
		SchemaVersion:     1,
		ReservedPageSlugs: reservedSlugs(articles),
		CalloutTypes:      markdown.CalloutTypes,
		GalleryAttrs:      galleryAttrs(gallery),
		GalleryLayouts:    markdown.GalleryLayouts,
		GallerySorts:      gallerySorts(gallery),
	}
	for _, th := range theme.Builtin.All() {
		c.StandardThemes = append(c.StandardThemes, standardTheme{
			ID: th.ID, Order: th.Order, Name: map[string]string{"ja": th.Label("ja"), "en": th.Label("en")}, Default: th.ID == theme.Default,
		})
	}
	for _, field := range []struct {
		name   string
		values []string
	}{
		{"reserved_page_slugs", c.ReservedPageSlugs}, {"gallery_attrs", c.GalleryAttrs}, {"gallery_sorts", c.GallerySorts},
	} {
		if len(field.values) == 0 {
			return fmt.Errorf("unable to read %s from SORUS source", field.name)
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(c)
}

func sourceString(expr ast.Expr) string {
	if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
		s, _ := strconv.Unquote(lit.Value)
		return s
	}
	return ""
}

func sourceIdent(expr ast.Expr) string {
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func declaredValue(file *ast.File, name string) ast.Expr {
	for spec := range ast.Preorder(file) {
		if v, ok := spec.(*ast.ValueSpec); ok {
			for i, id := range v.Names {
				if id.Name == name && i < len(v.Values) {
					return v.Values[i]
				}
			}
		}
	}
	return nil
}

func functionBody(file *ast.File, name string) *ast.BlockStmt {
	for _, decl := range file.Decls {
		if f, ok := decl.(*ast.FuncDecl); ok && f.Name.Name == name {
			return f.Body
		}
	}
	return nil
}

func reservedSlugs(file *ast.File) []string {
	lit, ok := declaredValue(file, "reservedPageSlugs").(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var slugs []string
	for _, expr := range lit.Elts {
		if entry, ok := expr.(*ast.KeyValueExpr); ok && sourceIdent(entry.Value) == "true" {
			slugs = append(slugs, sourceString(entry.Key))
		}
	}
	slices.Sort(slugs)
	return slugs
}

// Each gallery attribute regexp matches its name (or a group of aliases) before the equals sign.
var galleryAttrNames = regexp.MustCompile(`([a-z_]+(?:\|[a-z_]+)*)(?:\))?\\s\*=`)

func galleryAttrs(file *ast.File) []string {
	var attrs []string
	for n := range ast.Preorder(file) {
		v, ok := n.(*ast.ValueSpec)
		if !ok || len(v.Names) != 1 || len(v.Values) != 1 || !strings.HasSuffix(v.Names[0].Name, "Attr") {
			continue
		}
		if call, ok := v.Values[0].(*ast.CallExpr); ok && len(call.Args) == 1 {
			if match := galleryAttrNames.FindStringSubmatch(sourceString(call.Args[0])); match != nil {
				attrs = append(attrs, strings.Split(match[1], "|")...)
			}
		}
	}
	return attrs
}

func gallerySorts(file *ast.File) []string {
	body := functionBody(file, "gallerySort")
	if body == nil {
		return nil
	}
	var sorts []string
	for n := range ast.Preorder(body) {
		if c, ok := n.(*ast.CaseClause); ok {
			for _, expr := range c.List {
				if value := sourceString(expr); value != "" {
					sorts = append(sorts, value)
				}
			}
		}
	}
	return sorts
}
