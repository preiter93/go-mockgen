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
	"sort"
	"strconv"
	"strings"
	"text/template"
)

const annotation string = "mock:generate"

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
		Imports []string
		Mocks   []Mock
	}

	Mock struct {
		Name    string
		Methods []Method
	}

	Method struct {
		Name      string
		Signature string
		Args      string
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
		fmt.Printf("%v\n", string(generated))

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

	imports := make(map[string]bool)

	for _, iface := range findInterfaces(pkg.Files) {
		mock, err := generateInterface(fset, iface)
		if err != nil {
			return nil, err
		}

		data.Mocks = append(data.Mocks, mock)

		for _, spec := range iface.File.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return nil, err
			}

			imports[path] = true
		}
	}

	for path := range imports {
		data.Imports = append(data.Imports, path)
	}

	sort.Strings(data.Imports)

	return render(&data)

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

		signature, err := nodeString(fset, fn)
		if err != nil {
			return Mock{}, err
		}

		args, err := parameterNames(fn.Params)
		if err != nil {
			return Mock{}, err
		}

		methods = append(methods, Method{
			Name:      method.Names[0].Name,
			Signature: signature,
			Args:      args,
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

func parameterNames(fields *ast.FieldList) (string, error) {
	if fields == nil {
		return "", nil
	}

	var names []string

	for _, field := range fields.List {
		if len(field.Names) == 0 {
			return "", fmt.Errorf("unnamed parameters are not supported")
		}

		for _, name := range field.Names {
			arg := name.Name

			if _, ok := field.Type.(*ast.Ellipsis); ok {
				arg += "..."
			}

			names = append(names, arg)
		}
	}

	return strings.Join(names, ", "), nil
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
