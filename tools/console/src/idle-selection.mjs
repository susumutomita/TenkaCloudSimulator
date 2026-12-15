// The selection rule of a panel that does one piece of work at a time and
// loads the detail of the row its table has selected.

// selectWhenIdle moves the selection to items and starts the detail load of
// the selected row, unless work is running. active is the panel's ref to the
// work in flight, show puts the selection and an empty detail on screen, and
// load starts the row's detail load through the panel's runner. It answers
// whether the selection moved.
//
// While work runs the detail on screen belongs to the row that work was
// started for, and the runner drops any work offered meanwhile. A selection
// that moved then would never get its own detail: the load in flight would
// fill the screen under it, and the Data Pipeline panel's Save would send one
// pipeline's definition with another pipeline's ID. So the selection stays
// where it is; the panel also disables its rows while it is busy.
export function selectWhenIdle(active, items, show, load) {
  if (active.current) return false;
  show(items);
  if (items[0]) load(items[0]);
  return true;
}
