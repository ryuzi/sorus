// Command docs-contract prints the SORUS documentation contract from the source checkout.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sorus/internal/desktop"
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
	GoVersion         string          `json:"go_version"`
	SchemaVersion     int             `json:"schema_version"`
	StandardThemes    []standardTheme `json:"standard_themes"`
	ReservedPageSlugs []string        `json:"reserved_page_slugs"`
	CalloutTypes      []string        `json:"callout_types"`
	GalleryAttrs      []string        `json:"gallery_attrs"`
	GalleryLayouts    []string        `json:"gallery_layouts"`
	GallerySorts      []string        `json:"gallery_sorts"`
	HeadlessEndpoints []string        `json:"headless_endpoints"`
	CLISubcommands    []string        `json:"cli_subcommands"`
	EnvVars           []string        `json:"env_vars"`
}

func main() {
	if err := writeContract(os.Stdout, "."); err != nil {
		fmt.Fprintln(os.Stderr, "docs-contract:", err)
		os.Exit(1)
	}
}

func writeContract(out io.Writer, root string) error {
	version, err := moduleGoVersion(filepath.Join(root, "go.mod"))
	if err != nil {
		return err
	}
	// Read declarations that SORUS does not export. The command runs from the checkout root.
	sources := make(map[string]*ast.File)
	for _, path := range []string{
		"main.go", "internal/article/article.go", "internal/markdown/gallery.go", "internal/server/server.go", "internal/server/headless_api.go",
		"internal/ai/provider.go", "internal/server/handlers_ai_switch.go", "internal/server/handlers_settings_ai.go",
	} {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, path), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		sources[path] = f
	}
	gallery := sources["internal/markdown/gallery.go"]
	main := sources["main.go"]
	c := contract{
		GoVersion:         version,
		SchemaVersion:     1,
		ReservedPageSlugs: reservedSlugs(sources["internal/article/article.go"]),
		CalloutTypes:      markdown.CalloutTypes,
		GalleryAttrs:      galleryAttrs(gallery),
		GalleryLayouts:    markdown.GalleryLayouts,
		GallerySorts:      gallerySorts(gallery),
		HeadlessEndpoints: headlessEndpoints(sources["internal/server/server.go"], sources["internal/server/headless_api.go"]),
		CLISubcommands:    cliSubcommands(main),
		EnvVars:           envVars(main, sources["internal/ai/provider.go"], sources["internal/server/handlers_ai_switch.go"], sources["internal/server/handlers_settings_ai.go"]),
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
		{"headless_endpoints", c.HeadlessEndpoints}, {"cli_subcommands", c.CLISubcommands}, {"env_vars", c.EnvVars},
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

func moduleGoVersion(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == "go" {
			return fields[1], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("missing go directive in go.mod")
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

func headlessEndpoints(server, api *ast.File) []string {
	prefix := sourceString(declaredValue(api, "headlessDataPrefix"))
	if prefix == "" {
		return nil
	}
	var endpoints []string
	for n := range ast.Preorder(server) {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 || sourceIdent(call.Args[0]) != "headlessMethods" {
			continue
		}
		if path, ok := call.Args[1].(*ast.BinaryExpr); ok && path.Op == token.ADD && sourceIdent(path.X) == "headlessDataPrefix" {
			// The live handlers receive the whole filename in :file and require a .json suffix.
			endpoints = append(endpoints, prefix+strings.ReplaceAll(sourceString(path.Y), ":file", "<slug>.json"))
		}
	}
	return endpoints
}

func cliSubcommands(file *ast.File) []string {
	body := functionBody(file, "newServeFlagSet")
	if body == nil {
		return nil
	}
	var commands []string
	for n := range ast.Preorder(body) {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 || sourceIdent(call.Args[0]) != "out" {
			continue
		}
		// The export usage line concatenates the available theme IDs after the command.
		line := call.Args[1]
		for expr, ok := line.(*ast.BinaryExpr); ok && expr.Op == token.ADD; expr, ok = line.(*ast.BinaryExpr) {
			line = expr.X
		}
		args, ok := strings.CutPrefix(sourceString(line), "       sorus ")
		if !ok {
			continue
		}
		if args == "--version" {
			args = "version"
		}
		parts := strings.Fields(args)
		if n := slices.IndexFunc(parts, func(s string) bool { return strings.ContainsAny(s[:1], "[-<") }); n >= 0 {
			parts = parts[:n]
		}
		cmd := strings.Join(parts, " ")
		if cmd != "" && !slices.Contains(commands, cmd) {
			commands = append(commands, cmd)
		}
	}
	return commands
}

func envVars(files ...*ast.File) []string {
	keys := make(map[string]bool)
	for _, key := range desktop.ServerEnvVars {
		keys[key] = true
	}
	for _, file := range files {
		for n := range ast.Preorder(file) {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				continue
			}
			name := sourceIdent(call.Fun)
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sourceIdent(sel.X) == "os" {
				name = "os." + sel.Sel.Name
			}
			switch name {
			case "os.Getenv", "os.LookupEnv", "envOr", "splitEnvList", "getenv":
				arg := call.Args[0]
				if id := sourceIdent(arg); id != "" {
					arg = declaredValue(file, id)
				}
				if key := sourceString(arg); key != "" {
					keys[key] = true
				}
			}
		}
		// The listen address and AI credentials also read keys through loop variables.
		for _, name := range []string{"listenAddrFromEnv", "envAIKeys"} {
			for _, key := range loopValues(functionBody(file, name)) {
				keys[key] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

func loopValues(body *ast.BlockStmt) []string {
	if body == nil {
		return nil
	}
	var values []string
	for n := range ast.Preorder(body) {
		loop, ok := n.(*ast.RangeStmt)
		if !ok {
			continue
		}
		if list, ok := loop.X.(*ast.CompositeLit); ok {
			for _, expr := range list.Elts {
				if value := sourceString(expr); value != "" {
					values = append(values, value)
				}
			}
		}
	}
	return values
}
