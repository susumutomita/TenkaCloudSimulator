package provision

import (
	"fmt"
	"reflect"
	"slices"
)

const (
	tableType = "AWS::DynamoDB::Table"

	// TableIndexesType changes the global secondary indexes of a table that the
	// stack already has. The emulator refuses every change of them.
	TableIndexesType = "Custom::TenkaTableIndexes"
	// TableIndexesSuffix ends its logical ID, after the table's own.
	TableIndexesSuffix = "TenkaIndexes"
)

var (
	// indexProperties are what the helper of a table changes.
	indexProperties = []string{"AttributeDefinitions", "GlobalSecondaryIndexes"}
	// tableIdentity are the properties whose change replaces a table.
	tableIdentity = []string{"ImportSourceSpecification", "KeySchema", "LocalSecondaryIndexes", "TableName"}
)

// helpers are the types of the resources whose work an update without Tenka undoes,
// with the end of their logical ID.
var helpers = map[string]string{MFAType: MFASuffix, WebACLSettingsType: WebACLSettingsSuffix, TableIndexesType: TableIndexesSuffix, MethodResponsesType: MethodResponsesSuffix}

// KeepIndexes returns the tables whose helper changes their indexes, for the update that
// leads from the template of was to t, the one of now. Render leaves such a table the
// indexes that it has for the emulator, and the helper gets the new ones. ids are the
// physical IDs of the resources that the stack has, by logical ID.
//
// The helper comes before its table, so whoever waits for the table also waits for the
// indexes.
func (t *Template) KeepIndexes(now, was Values, ids map[string]string) (changed []string, err error) {
	t.physical = ids
	old := was.template.resources
	err = t.each([]string{tableType}, func(id, kind string, _, properties map[string]any) error {
		before := fields(old[id])
		if before["Type"] != kind || ids[id] == "" {
			return nil
		}
		present := fields(before["Properties"])
		if slices.ContainsFunc(tableIdentity, func(name string) bool {
			return !reflect.DeepEqual(now.fixed(properties[name]), was.fixed(present[name]))
		}) {
			return nil // The emulator replaces it, with everything that the template states.
		}
		wanted, kept := map[string]any{}, map[string]any{}
		for _, name := range indexProperties {
			if properties[name] != nil {
				wanted[name] = now.fixed(properties[name])
			}
			if present[name] != nil {
				kept[name] = was.fixed(present[name])
			}
		}
		helper := id + TableIndexesSuffix
		if fields(old[helper])["Type"] != TableIndexesType && reflect.DeepEqual(wanted, kept) {
			return nil
		}
		if err := t.free(helper); err != nil {
			return err
		}
		for _, name := range references(kept) {
			if old[name] != nil && t.resources[name] == nil {
				return fmt.Errorf("the emulator still reads the resource %s for the first indexes of %s. Keep %[1]s in the template, or give %[2]s another logical ID", name, id)
			}
		}
		t.kept[id] = kept
		changed = append(changed, id)
		return nil
	})
	return changed, err
}

// keepIndexes moves the indexes of a table to its helper.
func (t *Template) keepIndexes(id, topic string, resource, properties map[string]any) map[string]any {
	wanted := map[string]any{}
	for _, name := range indexProperties {
		if properties[name] != nil {
			wanted[name] = properties[name]
		}
		delete(properties, name)
		if t.kept[id][name] != nil {
			properties[name] = t.kept[id][name]
		}
	}
	after, _ := resource["DependsOn"].([]any)
	if name, ok := resource["DependsOn"].(string); ok {
		after = []any{name}
	}
	resource["DependsOn"] = append(slices.Clip(after), id+TableIndexesSuffix)
	return map[string]any{"Type": TableIndexesType, "Properties": map[string]any{
		"ServiceToken": topic, "TableName": t.physical[id], "Wanted": wanted,
		// The rollback of the first change deletes the helper. The table then gets these
		// indexes again.
		"Before": t.kept[id],
	}}
}
