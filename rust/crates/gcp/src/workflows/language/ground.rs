//! What a run shares among its threads: its budget, its clock and its seed.
use super::{
    Driver, Stop, Value,
    regex::{self, Span},
    value::{Fail, Fault, MAX_DATA, Map, R, WORD, memory_error},
    zone::{self, Zone},
};
use std::{
    cell::{Cell, RefCell},
    collections::BTreeMap,
    rc::Rc,
};

/// A run has a budget of work, so that no source, however its loops and
/// functions multiply, holds the processor for long. A unit is about a
/// nanosecond: a byte that is copied, or a part of a larger cost. What it does
/// not count, the clock of the driver does.
const MAX_WORK: u64 = 400_000_000;
/// The values that are computed while no variable holds them, such as the first
/// items of a list whose next item is a call.
const MAX_HELD: usize = 2 * MAX_DATA;

/// The cost of a part of an expression.
pub const NODE: usize = 50;
/// Of reading a time zone.
const ZONE: usize = 100_000;

pub struct Ground<'p> {
    pub environment: BTreeMap<String, String>,
    seed: Vec<u8>,
    uuids: Cell<u64>,
    pub now: Cell<i128>,
    driver: RefCell<&'p mut (dyn Driver + 'p)>,
    work: Cell<u64>,
    charges: Cell<u64>,
    /// Bytes of the variables, and of other values.
    pub used: Cell<usize>,
    held: Cell<usize>,
    /// Why the execution cannot go on.
    last: RefCell<Option<Fail>>,
    zones: RefCell<BTreeMap<String, Rc<Zone>>>,
}

impl<'p> Ground<'p> {
    pub fn new(
        environment: BTreeMap<String, String>,
        seed: Vec<u8>,
        began: i128,
        driver: &'p mut (dyn Driver + 'p),
    ) -> Self {
        Self {
            environment,
            seed,
            uuids: Cell::new(0),
            now: Cell::new(began),
            driver: RefCell::new(driver),
            work: Cell::new(0),
            charges: Cell::new(0),
            used: Cell::new(0),
            held: Cell::new(0),
            last: RefCell::new(None),
            zones: RefCell::default(),
        }
    }

    /// Takes from the budget of the run before the work is done.
    pub fn charge(&self, cost: usize) -> R<()> {
        let work = self.work.get() + cost as u64;
        self.work.set(work);
        if work > MAX_WORK {
            return self.fail(
                "The execution needs more computation than the limit of the simulator".into(),
            );
        }
        self.charges.set(self.charges.get() + 1);
        if self.charges.get().is_multiple_of(16) && self.last.borrow().is_none() {
            let why = self.driver.borrow_mut().interrupted();
            *self.last.borrow_mut() = why.map(Fail::from);
        }
        self.ended().map_or(Ok(()), Err)
    }
    /// Ends the execution. The first reason counts.
    pub fn fail<T>(&self, text: String) -> R<T> {
        let mut last = self.last.borrow_mut();
        let why = last.get_or_insert_with(|| limit("ResourceLimitError", text));
        Err(why.clone())
    }
    pub fn ended(&self) -> Option<Fail> {
        self.last.borrow().clone()
    }

    /// Counts values that no variable has, until it is dropped.
    pub fn held(&self) -> Held<'_> {
        Held {
            total: &self.held,
            size: 0,
        }
    }

    /// The time for the history.
    pub fn clock(&self) -> i128 {
        self.driver.borrow().now()
    }
    pub fn wait(
        &self,
        until: i128,
        entries: &mut [super::Entry],
        current: (&str, &str),
    ) -> Result<i128, Stop> {
        self.driver.borrow_mut().wait(until, entries, current)
    }

    /// A list that a function made, which it charges.
    pub fn list(&self, items: Vec<Value>) -> R<Value> {
        self.charge(NODE + items.len() * WORD)?;
        Value::list(items)
    }
    /// A copy of a map after a change.
    pub fn changed(
        &self,
        map: &Map,
        change: impl FnOnce(&mut BTreeMap<String, Value>) -> R<()>,
    ) -> R<Value> {
        self.charge(NODE + map.members.len() * 4 * WORD)?;
        let mut members = map.members.clone();
        change(&mut members)?;
        Value::map(members)
    }

    pub fn search(&self, text: &str, pattern: &str, most: usize) -> R<Vec<Span>> {
        regex::search(text, pattern, most, &mut |cost| self.charge(cost))
    }
    /// A zone of the tz database, which is read once.
    pub fn zone(&self, name: &str) -> R<Option<Rc<Zone>>> {
        if let Some(zone) = self.zones.borrow().get(name) {
            return Ok(Some(zone.clone()));
        }
        self.charge(ZONE)?;
        let zone = zone::find(name);
        if let Some(zone) = &zone {
            self.zones.borrow_mut().insert(name.into(), zone.clone());
        }
        Ok(zone)
    }

    /// Makes the next UUID of the execution. A run that starts again after a
    /// stop makes the same ones.
    pub fn uuid(&self) -> String {
        self.uuids.set(self.uuids.get() + 1);
        let mut id = super::hash::keyed(
            super::hash::Hash::Sha256,
            &self.seed,
            &self.uuids.get().to_be_bytes(),
        );
        id[6] = id[6] & 0x0F | 0x40;
        id[8] = id[8] & 0x3F | 0x80;
        let mut text = String::new();
        for (i, byte) in id[..16].iter().enumerate() {
            if matches!(i, 4 | 6 | 8 | 10) {
                text.push('-');
            }
            text += &format!("{byte:02x}");
        }
        text
    }
}

/// The values that one place of a run holds.
pub struct Held<'g> {
    total: &'g Cell<usize>,
    size: usize,
}
impl Held<'_> {
    pub fn add(&mut self, size: usize) -> R<()> {
        self.size += size;
        self.total.set(self.total.get() + size);
        if self.total.get() > MAX_HELD {
            return memory_error(format!(
                "The values of the steps that run are larger than the memory limit of {MAX_HELD} bytes"
            ));
        }
        Ok(())
    }
}
impl Drop for Held<'_> {
    fn drop(&mut self) {
        self.total.set(self.total.get() - self.size);
    }
}

/// An error that ends the execution: a workflow that caught it could go on.
pub fn limit(tag: &str, text: String) -> Fail {
    Fail::Raised(Rc::new(Fault::tagged(&[tag], text, true)))
}
