package catalog

import (
	"embed"
	"fmt"
)

//go:embed contracts/*.json
var contractFiles embed.FS

// HandedOver is a value that another part of this simulator makes and that
// applications then send to AWS as one member of an operation.
type HandedOver struct {
	Service, Operation string
	// Members leads from the input of the operation to the value. A list needs
	// no name of its own: its element is meant.
	Members []string
	Value   string
}

// CheckHandedOver refuses a value that the official model of the operation does
// not accept, so that an application never learns it from the AWS side.
func CheckHandedOver(values ...HandedOver) error {
	for _, v := range values {
		model, err := readModel(contractFiles, "contracts", v.Service)
		if err != nil {
			return err
		}
		op := model.Operations[v.Operation]
		if op == nil {
			return fmt.Errorf("catalog contract %s has no operation %s", v.Service, v.Operation)
		}
		at, shape := v.Service+" "+v.Operation, model.shape(op.Input)
		for _, name := range v.Members {
			member, ok := shape.Members[name]
			if !ok {
				return fmt.Errorf("%s has no member %s", at, name)
			}
			at, shape = at+"."+name, model.shape(member.Shape)
			for shape.Type == "list" {
				shape = model.shape(shape.Member.Shape)
			}
		}
		if shape.Type != "string" {
			return fmt.Errorf("%s is no string", at)
		}
		if err := stringRules(shape, v.Value, at); err != nil {
			return fmt.Errorf("the simulator makes %q, which AWS refuses: %w", v.Value, err)
		}
	}
	return nil
}
