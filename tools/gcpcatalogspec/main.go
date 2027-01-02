// Command gcpcatalogspec emits a development-only inventory of reviewed GCP
// bindings. It does not enable any method in the simulator.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"reflect"
	"runtime"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
)

type fields map[string]any
type hooks map[string]string

// Keep all declarative fields (including regexp text via MarshalText).
// Non-nil functions are dependencies, never serialized as executable logic.
func split(value any) (fields, hooks) {
	v := reflect.Indirect(reflect.ValueOf(value))
	data, deps := fields{}, hooks{}
	for i := 0; i < v.NumField(); i++ {
		name, field := v.Type().Field(i).Name, v.Field(i)
		if field.Kind() == reflect.Func {
			if !field.IsNil() {
				deps[name] = strings.TrimPrefix(runtime.FuncForPC(field.Pointer()).Name(), "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog.")
			}
		} else if !field.IsZero() {
			data[name] = field.Interface()
		}
	}
	return data, deps
}

func export() ([]fields, error) {
	var out []fields
	var plain, direct, collection, both int
	for _, api := range catalog.APIs() {
		spec, apiHooks := split(api)
		if len(apiHooks) > 0 {
			return nil, fmt.Errorf("unexpected API hooks on %s", api.Key)
		}
		collections := map[string]fields{}
		dependencies := map[string]hooks{}
		order := []string{}
		for _, c := range api.Collections {
			if collections[c.ID] != nil {
				return nil, fmt.Errorf("duplicate collection %s:%s", api.Key, c.ID)
			}
			data, h := split(c)
			if len(h) > 0 {
				data["Hooks"] = h
			}
			collections[c.ID] = data
			dependencies[c.ID] = h
			order = append(order, c.ID)
		}
		spec["Order"] = order
		spec["Collections"] = collections
		methods := map[string]fields{}
		for _, b := range api.Bindings {
			data, h := split(b)
			delete(data, "Method")
			if len(h) > 0 {
				data["Hooks"] = h
			}
			c, ok := dependencies[b.Collection]
			if !ok && b.Collection != "" {
				return nil, fmt.Errorf("unknown collection %s:%s", api.Key, b.Collection)
			}
			if len(c) > 0 {
				data["CollectionHooks"] = c
			}
			switch {
			case len(h) > 0 && len(c) > 0:
				both++
			case len(h) > 0:
				direct++
			case len(c) > 0:
				collection++
			default:
				plain++
				data["DefinitionOnly"] = true
			}
			if methods[b.Method] != nil {
				return nil, fmt.Errorf("duplicate %s:%s", api.Key, b.Method)
			}
			methods[b.Method] = data
		}
		spec["Bindings"] = methods
		out = append(out, spec)
	}
	fmt.Fprintf(os.Stderr, "APIs=%d bindings=%d definition-only=%d binding-only=%d collection-only=%d both=%d\n", len(out), plain+direct+collection+both, plain, direct, collection, both)
	return out, nil
}

func main() {
	sample := flag.Bool("fixture", false, "emit one synthetic Go lifecycle instead of the binding inventory")
	flag.Parse()
	var out any
	var err error
	if *sample {
		out, err = fixture()
	} else {
		out, err = export()
	}
	if err != nil {
		log.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(out); err != nil {
		log.Fatal(err)
	}
}
