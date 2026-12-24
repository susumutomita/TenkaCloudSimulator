import React from 'react';
import Table from '@cloudscape-design/components/table';

// The only table of the console whose rows can be selected. Cloudscape does
// not name the control of a row by itself, so a screen reader would say only
// "radio button". label, the name of the table, and rowName(row), the name or
// the ID of a row, are therefore required and come first, and build.mjs refuses
// a table that selects rows in any other way.
//
// With allLabel, the name of the control that selects every row, several rows
// can be selected; without it one row can. selectable={false} shows the same
// table without the controls. Everything else goes to the Cloudscape Table.
export default function SelectableTable({label, rowName, allLabel, selectable = true, ariaLabels, ...table}) {
  return <Table {...table} selectionType={selectable ? (allLabel ? 'multi' : 'single') : undefined}
    ariaLabels={{...ariaLabels, selectionGroupLabel: label, itemSelectionLabel: (_, row) => rowName(row), allItemsSelectionLabel: () => allLabel}}/>;
}
