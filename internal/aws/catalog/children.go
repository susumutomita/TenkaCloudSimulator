package catalog

import (
	"fmt"
	"maps"
)

// Children declares the child resources a create request carries in one of its
// list members. Each structure of the list becomes one child, stored in the
// transaction that creates its parent, so neither exists without the other.
type Children struct {
	// Member is the list member of the create request.
	Member string
	// Kind is the child resource kind; its Parent is the created resource.
	Kind string
	// IDs is the member of the parent that lists the child identifiers.
	IDs string
	// CopyTags is a boolean member of the request that copies its tags to
	// every child. Without it the children start with no tags.
	CopyTags string
}

// bindChildren checks a Children declaration against the official shapes.
func bindChildren(spec *Service, model *Model, op *Op, input *Shape) error {
	with := op.Children
	if with == nil {
		return nil
	}
	parent, child := spec.resource(op.Resource), spec.resource(with.Kind)
	if op.Kind != Create || input == nil || parent == nil || child == nil || child.Parent != parent.Kind ||
		model.shape(parent.Shape).Members[with.IDs].Shape == "" || with.CopyTags != "" && input.Members[with.CopyTags].Shape == "" {
		return fmt.Errorf("catalog %s operation %s creates children the model or the specification does not define", spec.Model, op.Name)
	}
	list := model.Shapes[input.Members[with.Member].Shape]
	if list == nil || list.Type != "list" || model.shape(list.Member.Shape).Type != "structure" {
		return fmt.Errorf("catalog %s operation %s has no list of structures in %s", spec.Model, op.Name, with.Member)
	}
	return nil
}

// childRow prepares one child of a new parent, as a create request with the
// given input shape and members would.
func (q *request) childRow(parent *row, kind, shape string, input map[string]any) (row, error) {
	one := *q
	one.op = &Op{Name: q.op.Name, Kind: Create, Resource: kind}
	one.official = &Operation{Name: q.op.Name, Input: shape}
	one.input, one.owner = input, parent
	child, _, err := one.prepareCreate(0)
	return child, err
}

// childRows prepares one child per structure of the declared request member,
// as a create request of its own would, authorizes it and names it in parent.
func (q *request) childRows(parent *row) ([]row, error) {
	with := q.op.Children
	if with == nil {
		return nil, nil
	}
	items, _ := q.input[with.Member].([]any)
	res := q.b.spec.resource(with.Kind)
	list := q.b.model.shape(q.b.model.shape(q.official.Input).Members[with.Member].Shape)
	children, ids := []row{}, []any{}
	for _, item := range items {
		child, err := q.childRow(parent, with.Kind, list.Member.Shape, item.(map[string]any))
		if err != nil {
			return nil, err
		}
		actions := []string{res.CreateAction}
		if q.input[with.CopyTags] == true && len(parent.Tags) > 0 {
			child.Tags = maps.Clone(parent.Tags)
			actions = append(actions, res.TagOnCreate)
		}
		for _, action := range actions {
			if action == "" {
				continue
			}
			if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+action, child.ARN); err != nil {
				return nil, err
			}
		}
		children, ids = append(children, child), append(ids, child.ID)
	}
	if len(ids) > 0 {
		parent.Document[with.IDs] = ids
	}
	return children, nil
}

// authorizeChildDeletion requires the DeleteAction of every child that the
// deletion of r removes with it.
func (q *request) authorizeChildDeletion(r row, kinds []string) error {
	for _, kind := range kinds {
		action := q.b.spec.resource(kind).DeleteAction
		if action == "" {
			continue
		}
		children, err := list(q.e.store.db, r.Service, r.Region, kind, r.ID)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+action, child.ARN); err != nil {
				return err
			}
		}
	}
	return nil
}
