// Command azurecatalogspec emits a development-only inventory of the reviewed
// Azure resource providers. It does not enable any operation in the simulator.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"reflect"
	"sort"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
)

type fields map[string]any

// split keeps the declarative fields of a specification. The names of its
// functions are listed under Hooks: they are work for a port, not data.
func split(value any) fields {
	v := reflect.Indirect(reflect.ValueOf(value))
	data, hooks := fields{}, []string{}
	for i := 0; i < v.NumField(); i++ {
		name, field := v.Type().Field(i).Name, v.Field(i)
		switch {
		case field.Kind() == reflect.Func:
			if !field.IsNil() {
				hooks = append(hooks, name)
			}
		case !field.IsZero():
			data[name] = field.Interface()
		}
	}
	if len(hooks) > 0 {
		data["Hooks"] = hooks
	}
	return data
}

// generated writes a value that only a new resource gets as {"$initially": v}.
func generated(value any) any {
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Struct {
		return value
	}
	inner := v.Field(0).Elem()
	switch inner.Kind() {
	case reflect.Bool:
		return fields{"$initially": inner.Bool()}
	case reflect.Int64:
		return fields{"$initially": inner.Int()}
	case reflect.String:
		return fields{"$initially": inner.String()}
	}
	panic(fmt.Sprintf("unexpected initial value %v", inner))
}

func describe(t *arm.ResourceType) fields {
	out := split(t)
	if len(t.Generate) > 0 {
		values := fields{}
		for path, value := range t.Generate {
			values[path] = generated(value)
		}
		out["Generate"] = values
	}
	if len(t.Derived) > 0 {
		members := []string{}
		for member := range t.Derived {
			members = append(members, member)
		}
		sort.Strings(members)
		out["Derived"] = members
	}
	if len(t.First) > 0 {
		children := []fields{}
		for _, first := range t.First {
			child := fields{"Type": first.Type, "Name": first.Name, "Body": first.Body()}
			if first.Fixed {
				child["Fixed"] = true
			}
			children = append(children, child)
		}
		out["First"] = children
	}
	refs := []fields{}
	for _, ref := range t.Refs {
		refs = append(refs, split(ref))
	}
	if len(refs) > 0 {
		out["Refs"] = refs
	}
	return out
}

func export() []fields {
	out := []fields{}
	for _, p := range arm.Providers() {
		spec := split(p)
		types, bindings, handlers, protocol := []fields{}, []fields{}, []fields{}, []fields{}
		for _, t := range p.Types {
			types = append(types, describe(t))
		}
		for _, b := range p.Bindings {
			bindings = append(bindings, split(b))
		}
		for _, h := range p.Handlers {
			handler := split(h)
			delete(handler, "Hooks")
			handlers = append(handlers, handler)
		}
		for _, a := range p.Protocol {
			address := split(a)
			delete(address, "Hooks")
			protocol = append(protocol, address)
		}
		spec["Types"], spec["Bindings"] = types, bindings
		if len(handlers) > 0 {
			spec["Handlers"] = handlers
		}
		if len(protocol) > 0 {
			spec["Protocol"] = protocol
		}
		out = append(out, spec)
	}
	return out
}

func main() {
	if err := json.NewEncoder(os.Stdout).Encode(export()); err != nil {
		log.Fatal(err)
	}
}
