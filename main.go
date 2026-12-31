package main

import (
	"bytes"
	"embed"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
)

const annotation string = "mock:generate"

var majorVersion = regexp.MustCompile(`^v[0-9]+$`)

//go:embed templates/*.tmpl
var templates embed.FS

type (
	Config struct {
		dir    string
		output string
	}

	Package struct {
		Dir   string
		Name  string
		Files []*ast.File
	}

	Interface struct {
		Name string
		Type *ast.InterfaceType
		File *ast.File
	}

	MockData struct {
		Package string
		Imports []Import
		Mocks   []Mock
	}

	Mock struct {
		Name    string
		Methods []Method
	}

	Import struct {
		Name string
		Path string
	}

	Parameter struct {
		Name          string
		Field         string
		FieldType     string
		SignatureType string
		Variadic      bool
	}

	Method struct {
		Name       string
		Signature  string
		Args       string
		CallName   string
		CallField  string
		Parameters []Parameter
		Results    string
		ResultArgs string
	}
)

func main() {
	dir := flag.String("dir", ".", "Directory to scan recursively")
	output := flag.String("output", "mocks_test.go", "Output filename")
	flag.Parse()

	config := &Config{
		dir:    *dir,
		output: *output,
	}

	err := run(config)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(config *Config) error {
	fset := token.NewFileSet()
	packages := make(map[string]*Package)

	err := filepath.WalkDir(config.dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		if strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}

		packageDir := filepath.Dir(path)

		key := packageDir + ":" + file.Name.Name

		pkg, ok := packages[key]
		if !ok {
			pkg = &Package{
				Dir:  packageDir,
				Name: file.Name.Name,
			}
			packages[key] = pkg
		}

		pkg.Files = append(pkg.Files, file)

		return nil
	})
	if err != nil {
		return err
	}

	for _, pkg := range packages {
		interfaces := findInterfaces(pkg.Files)
		if len(interfaces) == 0 {
			continue
		}

		generated, err := generatePackage(fset, *pkg)
		if err != nil {
			return err
		}
		// fmt.Printf("%v\n", string(generated))

		outputPath := filepath.Join(pkg.Dir, config.output)

		if err := os.WriteFile(outputPath, generated, 0644); err != nil {
			return err
		}
	}

	return nil
}

func findInterfaces(files []*ast.File) []Interface {
	var result []Interface

	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}

			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)

				interfaceType, ok := ts.Type.(*ast.InterfaceType)
				if !ok {
					continue
				}

				if !hasAnnotation(gen.Doc, ts.Doc) {
					continue
				}

				result = append(result, Interface{
					Name: ts.Name.Name,
					Type: interfaceType,
					File: file,
				})
			}
		}
	}

	return result
}

func hasAnnotation(groups ...*ast.CommentGroup) bool {
	for _, group := range groups {
		if group == nil {
			continue
		}

		for _, comment := range group.List {
			if strings.Contains(comment.Text, annotation) {
				return true
			}
		}
	}

	return false
}

func generatePackage(fset *token.FileSet, pkg Package) ([]byte, error) {
	data := MockData{
		Package: pkg.Name,
	}

	imports := map[Import]bool{{Path: "slices"}: true, {Path: "sync"}: true}

	for _, iface := range findInterfaces(pkg.Files) {
		mock, err := generateInterface(fset, iface)
		if err != nil {
			return nil, err
		}

		data.Mocks = append(data.Mocks, mock)

		used, err := usedImports(iface)
		if err != nil {
			return nil, err
		}

		for _, imp := range used {
			imports[imp] = true
		}
	}

	for imp := range imports {
		data.Imports = append(data.Imports, imp)
	}

	sort.Slice(data.Imports, func(i, j int) bool {
		return data.Imports[i].Path < data.Imports[j].Path
	})

	return render(&data)

}

// usedImports returns the imports of the interface's file that the
// interface references, keeping their aliases.
func usedImports(iface Interface) ([]Import, error) {
	referenced := make(map[string]bool)

	ast.Inspect(iface.Type, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}

		if ident, ok := selector.X.(*ast.Ident); ok {
			referenced[ident.Name] = true
		}

		return true
	})

	var imports []Import

	for _, spec := range iface.File.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, err
		}

		imp := Import{Path: path}
		name := assumedPackageName(path)

		if spec.Name != nil {
			imp.Name = spec.Name.Name
			name = spec.Name.Name
		}

		if referenced[name] {
			imports = append(imports, imp)
		}
	}

	return imports, nil
}

// assumedPackageName guesses the package name from its import path, the
// same way goimports does: "github.com/go-yaml/yaml.v3" becomes "yaml" and
// "github.com/jackc/pgx/v5" becomes "pgx".
func assumedPackageName(path string) string {
	elements := strings.Split(path, "/")
	name := elements[len(elements)-1]

	if len(elements) > 1 && majorVersion.MatchString(name) {
		name = elements[len(elements)-2]
	}

	name = strings.TrimPrefix(name, "go-")

	if index := strings.IndexAny(name, ".-"); index >= 0 {
		name = name[:index]
	}

	return name
}

func generateInterface(fset *token.FileSet, iface Interface) (Mock, error) {
	var methods []Method

	for _, method := range iface.Type.Methods.List {
		if len(method.Names) == 0 {
			return Mock{}, fmt.Errorf(
				"embedded interfaces are not supported: %s", iface.Name,
			)
		}

		fn, ok := method.Type.(*ast.FuncType)
		if !ok {
			continue
		}

		parameters, err := parameters(fset, fn.Params)
		if err != nil {
			return Mock{}, err
		}

		resultTypes, err := resultTypes(fset, fn.Results)
		if err != nil {
			return Mock{}, err
		}

		var signatureParameters []string
		var args []string

		for _, parameter := range parameters {
			signatureParameters = append(signatureParameters, parameter.Name+" "+parameter.SignatureType)

			arg := parameter.Name
			if parameter.Variadic {
				arg += "..."
			}
			args = append(args, arg)
		}

		var results []string
		var resultArgs []string

		for index, resultType := range resultTypes {
			name := fmt.Sprintf("result%d", index)
			results = append(results, name+" "+resultType)
			resultArgs = append(resultArgs, name)
		}

		signature := "(" + strings.Join(signatureParameters, ", ") + ")"

		switch len(resultTypes) {
		case 0:
		case 1:
			signature += " " + resultTypes[0]
		default:
			signature += " (" + strings.Join(resultTypes, ", ") + ")"
		}

		methods = append(methods, Method{
			Name:       method.Names[0].Name,
			Signature:  signature,
			Args:       strings.Join(args, ", "),
			CallName:   "Mock" + iface.Name + method.Names[0].Name + "Call",
			CallField:  strings.ToLower(method.Names[0].Name[:1]) + method.Names[0].Name[1:] + "Calls",
			Parameters: parameters,
			Results:    strings.Join(results, ", "),
			ResultArgs: strings.Join(resultArgs, ", "),
		})
	}

	return Mock{
		Name:    iface.Name,
		Methods: methods,
	}, nil
}

func nodeString(fset *token.FileSet, node ast.Node) (string, error) {
	var buf bytes.Buffer

	if err := format.Node(&buf, fset, node); err != nil {
		return "", err
	}

	return buf.String(), nil
}

func parameters(fset *token.FileSet, fields *ast.FieldList) ([]Parameter, error) {
	if fields == nil {
		return nil, nil
	}

	var params []Parameter

	for _, field := range fields.List {
		signatureType, err := nodeString(fset, field.Type)
		if err != nil {
			return nil, err
		}

		fieldType := signatureType
		_, variadic := field.Type.(*ast.Ellipsis)
		if variadic {
			fieldType = "[]" + strings.TrimPrefix(signatureType, "...")
		}

		names := field.Names
		if len(names) == 0 {
			names = []*ast.Ident{{Name: ""}}
		}

		for _, name := range names {
			params = append(params, Parameter{
				Name:          parameterName(name.Name, len(params)),
				Field:         fieldName(name.Name, len(params)),
				FieldType:     fieldType,
				SignatureType: signatureType,
				Variadic:      variadic,
			})
		}
	}

	return params, nil
}

// parameterName renames parameters that are unnamed, blank or would clash
// with the identifiers used in the generated mock methods.
func parameterName(name string, index int) string {
	if name == "" || name == "_" || name == "mock" || name == "function" || strings.HasPrefix(name, "result") {
		return fmt.Sprintf("arg%d", index)
	}

	return name
}

func fieldName(name string, index int) string {
	if name == "" || name == "_" {
		return fmt.Sprintf("Arg%d", index)
	}

	return strings.ToUpper(name[:1]) + name[1:]
}

func resultTypes(fset *token.FileSet, fields *ast.FieldList) ([]string, error) {
	if fields == nil {
		return nil, nil
	}

	var types []string

	for _, field := range fields.List {
		typ, err := nodeString(fset, field.Type)
		if err != nil {
			return nil, err
		}

		for range max(len(field.Names), 1) {
			types = append(types, typ)
		}
	}

	return types, nil
}

func render(data *MockData) ([]byte, error) {
	tmpl, err := template.ParseFS(
		templates,
		"templates/mock.tmpl",
	)
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}

	var buf bytes.Buffer

	err = tmpl.Execute(&buf, data)
	if err != nil {
		return nil, fmt.Errorf("execute template: %w", err)
	}

	return format.Source(buf.Bytes())
}
