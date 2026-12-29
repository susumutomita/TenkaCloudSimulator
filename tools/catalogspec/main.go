package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	dir           = "rust/generated/catalog"
	functionsFile = dir + "-functions.jsonl"
	patternsFile  = dir + "-patterns.jsonl"
)

var serviceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func main() {
	check := flag.Bool("check", false, "verify checked-in definitions, indexes and operation inventory without writing")
	flag.Parse()
	log.SetFlags(0)
	if flag.NArg() != 0 {
		log.Fatal("usage: go run ./tools/catalogspec [-check]")
	}
	if err := run(*check); err != nil {
		log.Fatal(err)
	}
}

func run(check bool) error {
	services := catalog.Services()
	files := map[string][]byte{}
	h := hooks{}
	var ops []string
	var resources, small, custom int
	for _, s := range services {
		file := dir + "/" + s.Model + ".json"
		if !serviceName.MatchString(s.Model) || files[file] != nil {
			return fmt.Errorf("invalid or duplicate model %q", s.Model)
		}
		value, err := h.value(s.Model, reflect.ValueOf(s))
		if err != nil {
			return err
		}
		data, err := serviceJSON(value.(map[string]any))
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		files[file] = data
		resources += len(s.Resources)
		for _, op := range s.Ops {
			ops = append(ops, s.Model+":"+op.Name)
			if op.Handle != nil {
				custom++
				continue
			}
			v := reflect.ValueOf(op)
			for i := range v.NumField() {
				if field := v.Field(i); field.Kind() == reflect.Func && !field.IsNil() {
					small++
					break
				}
			}
		}
	}
	slices.Sort(ops)
	fmt.Printf("services %d, resources %d, operations %d (table %d, hooks %d, handlers %d), function sites %d\n", len(services), resources, len(ops), len(ops)-small-custom, small, custom, len(h))
	var functions bytes.Buffer
	enc := json.NewEncoder(&functions)
	for _, key := range slices.Sorted(maps.Keys(h)) {
		if err := enc.Encode(h[key]); err != nil {
			return err
		}
	}
	files[functionsFile] = functions.Bytes()
	audit, err := auditPatterns(services)
	if err != nil {
		return err
	}
	files[patternsFile] = audit

	if !check {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected catalog directory %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var problems []error
	for _, entry := range entries {
		path := dir + "/" + entry.Name()
		if !strings.HasSuffix(path, ".json") {
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("expected a regular definition: %s", path)
		}
		if _, ok := files[path]; ok {
			continue
		}
		if check {
			problems = append(problems, fmt.Errorf("obsolete: %s", path))
			continue
		}
		// Only remove an old service export, never an unrelated JSON file.
		var old struct{ Model string }
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if json.Unmarshal(data, &old) != nil || !serviceName.MatchString(old.Model) || old.Model+".json" != entry.Name() {
			return fmt.Errorf("cannot identify obsolete service export %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		fmt.Println("removed", path)
	}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if err := syncFile(file, files[file], check); err != nil {
			problems = append(problems, err)
		}
	}
	if check {
		if err := inventory(ops); err != nil {
			problems = append(problems, err)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w\nregenerate with GOTOOLCHAIN=go1.26.12 go run -trimpath ./tools/catalogspec", errors.Join(problems...))
	}
	return nil
}

func inventory(ops []string) error {
	data, err := os.ReadFile("rust/parity/inventory.json")
	if err != nil {
		return err
	}
	var lists map[string][]string
	if err := json.Unmarshal(data, &lists); err != nil {
		return err
	}
	want := lists["aws.catalog.ops"]
	slices.Sort(want)
	if !slices.Equal(ops, want) {
		i := 0
		for i < min(len(ops), len(want)) && ops[i] == want[i] {
			i++
		}
		return fmt.Errorf("aws.catalog.ops differs at %d: Go %s, inventory %s", i, append(ops, "<end>")[i], append(want, "<end>")[i])
	}
	return nil
}

// Keep each operation and resource on its own line. All nested maps use
// encoding/json's stable key order. Preserve slice order and empty values.
func serviceJSON(fields map[string]any) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString("{\n")
	for i, key := range slices.Sorted(maps.Keys(fields)) {
		if i != 0 {
			out.WriteString(",\n")
		}
		fmt.Fprintf(&out, "  %q: ", key)
		items, ok := fields[key].([]any)
		if !ok || len(items) == 0 {
			b, err := json.Marshal(fields[key])
			if err != nil {
				return nil, err
			}
			out.Write(b)
			continue
		}
		out.WriteString("[\n")
		for j, item := range items {
			b, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			if j != 0 {
				out.WriteString(",\n")
			}
			out.WriteString("    ")
			out.Write(b)
		}
		out.WriteString("\n  ]")
	}
	out.WriteString("\n}\n")
	return out.Bytes(), nil
}

func syncFile(path string, want []byte, check bool) error {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("expected regular file %s", path)
	}
	have, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && bytes.Equal(have, want) {
		return nil
	}
	if check {
		if err != nil {
			return err
		}
		a, b := bytes.Split(have, []byte("\n")), bytes.Split(want, []byte("\n"))
		for i := range min(len(a), len(b)) {
			if !bytes.Equal(a[i], b[i]) {
				return fmt.Errorf("%s:%d stale\n- %s\n+ %s", path, i+1, a[i], b[i])
			}
		}
		return fmt.Errorf("%s:%d length differs", path, min(len(a), len(b)))
	}
	return os.WriteFile(path, want, 0644)
}
