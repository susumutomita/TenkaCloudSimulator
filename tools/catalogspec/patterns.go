package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"os/exec"
	"regexp"
	"regexp/syntax"
	"strconv"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

type finding struct {
	Pattern   string   `json:"pattern"`
	Locations []string `json:"locations"`
	Kind      string   `json:"kind"`
	Witness   *string  `json:"witness,omitempty"`
}

func auditPatterns(services []*catalog.Service) ([]byte, error) {
	expressions, err := patterns(services)
	if err != nil {
		return nil, err
	}
	// Match the wrapper and the non-compiling case in catalog.compiledPattern.
	// syntax.String expands character classes using Go's actual Unicode tables.
	input := map[string][2]any{}
	compiled := map[string]*regexp.Regexp{}
	count := 0
	for pattern, paths := range expressions {
		count += len(paths)
		raw := "^(?:" + pattern + ")$"
		expanded := ""
		if re, err := regexp.Compile(raw); err == nil {
			parsed, err := syntax.Parse(raw, syntax.Perl)
			if err != nil {
				return nil, err
			}
			expanded = parsed.String()
			compiled[pattern] = re
		}
		input[pattern] = [2]any{expanded, paths}
	}
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("cargo", "run", "--quiet", "--locked", "--release", "-p", "tenka-parity", "--", "catalog-patterns")
	cmd.Dir = "rust"
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = os.Stderr
	result, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("Rust pattern audit: %w", err)
	}
	var findings []finding
	if err := json.Unmarshal(result, &findings); err != nil {
		return nil, err
	}
	var report bytes.Buffer
	enc := json.NewEncoder(&report)
	counts := map[string]int{}
	for _, f := range findings {
		// The witness must actually distinguish the two native matchers.
		re := compiled[f.Pattern]
		switch f.Kind {
		case "go-matches", "rust-matches":
			if re == nil || f.Witness == nil || re.MatchString(*f.Witness) != (f.Kind == "go-matches") {
				return nil, fmt.Errorf("unconfirmed difference for %q", f.Pattern)
			}
		case "unsupported-rust", "unsupported-go", "unsupported-both":
		default:
			return nil, fmt.Errorf("unexpected regex result %q", f.Kind)
		}
		counts[f.Kind]++
		if err := enc.Encode(f); err != nil {
			return nil, err
		}
	}
	fmt.Printf("patterns %d at %d locations: %v\n", len(expressions), count, counts)
	return report.Bytes(), nil
}

// Also audit the named regexp declarations in files defining catalog services.
// A bare MatchString searches anywhere, unlike a shape's whole-string match.
func (d *declarations) collectPatterns(file *ast.File, set *token.FileSet) error {
	var service bool
	var values []*ast.ValueSpec
	for _, decl := range file.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range g.Specs {
			v, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			values = append(values, v)
			for _, x := range v.Values {
				if ref, ok := x.(*ast.UnaryExpr); ok && ref.Op == token.AND {
					if lit, ok := ref.X.(*ast.CompositeLit); ok && astName(lit.Type) == "Service" {
						service = true
					}
				}
			}
		}
	}
	if !service {
		return nil
	}
	constants := map[string]string{}
	for _, v := range values {
		if len(v.Values) == 1 && len(v.Names) == 1 {
			if lit, ok := v.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				constants[v.Names[0].Name], _ = strconv.Unquote(lit.Value)
			}
		}
	}
	for _, v := range values {
		for _, x := range v.Values {
			call, ok := x.(*ast.CallExpr)
			if !ok {
				continue
			}
			fn, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || astName(fn.X) != "regexp" || (fn.Sel.Name != "MustCompile" && fn.Sel.Name != "Compile") {
				continue
			}
			p, err := patternText(call.Args[0], constants)
			pos := set.Position(call.Pos())
			if err != nil {
				return fmt.Errorf("%s: %w", pos, err)
			}
			raw := "(?s:.*)(?:" + p + ")(?s:.*)"
			d.patterns[raw] = append(d.patterns[raw], fmt.Sprintf("%s:%d", pos.Filename, pos.Line))
		}
	}
	return nil
}

func patternText(x ast.Expr, constants map[string]string) (string, error) {
	switch v := x.(type) {
	case *ast.BasicLit:
		if v.Kind == token.STRING {
			return strconv.Unquote(v.Value)
		}
	case *ast.Ident:
		if s, ok := constants[v.Name]; ok {
			return s, nil
		}
	case *ast.BinaryExpr:
		if v.Op == token.ADD {
			a, err := patternText(v.X, constants)
			if err != nil {
				return "", err
			}
			b, err := patternText(v.Y, constants)
			return a + b, err
		}
	}
	return "", fmt.Errorf("unresolved catalog pattern")
}
