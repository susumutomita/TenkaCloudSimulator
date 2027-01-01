//! Which admitted builds run, and which wait for their turn. The limits count
//! the builds of all Regions.
use std::collections::BTreeMap;

// Simulator limits, not AWS quotas: the container builds that work at once, the
// containers with those of builds that wait for a build they started, and the
// builds that can wait for their turn.
pub const WORKING: usize = 8;
pub const CONTAINERS: usize = 4 * WORKING;
pub const QUEUED: usize = 5 * WORKING;

/// The name of the role session of a build. The UUID of the build follows.
pub const SESSION: &str = "AWSCodeBuild-";

#[derive(Debug, Default)]
struct Slot {
    /// The build that started this one, if any.
    parent: Option<String>,
    /// The running builds that this one started.
    children: usize,
    running: bool,
}

#[derive(Debug, PartialEq)]
pub struct Full;

impl std::fmt::Display for Full {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "The simulator runs at most {WORKING} container builds at once and lets {QUEUED} more wait."
        )
    }
}

/// Every admitted build until its container is gone. A stopped build counts
/// until then.
#[derive(Debug, Default)]
pub struct Line {
    active: BTreeMap<String, Slot>,
    /// The builds that wait, in the order of their admission.
    queue: Vec<String>,
}

impl Line {
    /// Admit a build. `session` is the name of the role session that asked for
    /// it, which tells the build that started this one. Returns whether the
    /// build has its turn at once. Nothing remains of a build that is refused.
    pub fn admit(&mut self, id: &str, session: &str) -> Result<bool, Full> {
        let parent = session
            .strip_prefix(SESSION)
            .filter(|uuid| !uuid.is_empty())
            .and_then(|uuid| {
                self.active
                    .keys()
                    .rev()
                    .find(|name| {
                        name.strip_suffix(uuid)
                            .is_some_and(|name| name.ends_with(':'))
                    })
                    .cloned()
            });
        self.active.insert(
            id.to_owned(),
            Slot {
                parent,
                ..Slot::default()
            },
        );
        self.queue.push(id.to_owned());
        let started = self.advance();
        if self.queue.len() > QUEUED {
            self.queue.pop();
            self.active.remove(id);
            return Err(Full);
        }
        Ok(started.iter().any(|name| name == id))
    }

    /// Start the builds whose turn it is. A build that started others can wait
    /// for them, so it does not count as working while one of them runs, and
    /// its first one takes its place at once. Otherwise builds that fill the
    /// limit and wait for builds in the queue would never end.
    fn advance(&mut self) -> Vec<String> {
        let running = || self.active.values().filter(|slot| slot.running);
        let mut containers = running().count();
        let mut working = running().filter(|slot| slot.children == 0).count();
        let (mut waiting, mut started) = (Vec::new(), Vec::new());
        for id in std::mem::take(&mut self.queue) {
            let parent = self.active.get(&id).and_then(|slot| slot.parent.clone());
            let takes_place = parent
                .as_ref()
                .and_then(|name| self.active.get(name))
                .is_some_and(|slot| slot.running && slot.children == 0);
            let more = usize::from(!takes_place);
            if containers == CONTAINERS || working + more > WORKING {
                waiting.push(id);
                continue;
            }
            containers += 1;
            working += more;
            if let Some(slot) = parent.and_then(|name| self.active.get_mut(&name)) {
                slot.children += 1;
            }
            if let Some(slot) = self.active.get_mut(&id) {
                slot.running = true;
            }
            started.push(id);
        }
        self.queue = waiting;
        started
    }

    /// Forget a build whose container is gone. Returns the builds whose turn
    /// it is now.
    pub fn release(&mut self, id: &str) -> Vec<String> {
        let Some(slot) = self.active.remove(id) else {
            return Vec::new();
        };
        self.queue.retain(|waiting| waiting != id);
        let mut inherited = 0;
        // The builds that it leaves behind belong to the build that started it.
        // Otherwise that one would count again while they still have its place.
        for child in self.active.values_mut() {
            if child.parent.as_deref() == Some(id) {
                child.parent.clone_from(&slot.parent);
                inherited += usize::from(child.running);
            }
        }
        if let Some(parent) = slot.parent.and_then(|name| self.active.get_mut(&name)) {
            parent.children = parent.children + inherited - usize::from(slot.running);
        }
        self.advance()
    }
}
