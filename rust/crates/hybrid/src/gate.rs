//! Many readers or one writer, in threads that may block. A wait ends with its
//! context, which a lock of the standard library cannot do.
use crate::clock::{Ctx, Ended, TICK};
use std::{
    fmt,
    sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError},
};

#[derive(Default)]
struct State {
    readers: usize,
    writing: bool,
    waiting: usize, // writers, which go before new readers
}

#[derive(Clone, Default)]
pub struct Gate(Arc<(Mutex<State>, Condvar)>);

/// The place of one reader or of the writer. Its end opens the gate again.
pub struct Place {
    gate: Gate,
    writes: bool,
}

#[derive(Debug)]
pub struct Busy(pub Ended);

impl fmt::Display for Busy {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "another change did not finish in time: {}", self.0)
    }
}

impl std::error::Error for Busy {}

impl Gate {
    fn state(&self) -> MutexGuard<'_, State> {
        self.0.0.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn enter(
        &self,
        ctx: &Ctx,
        mut state: MutexGuard<'_, State>,
        closed: impl Fn(&State) -> bool,
        take: impl FnOnce(&mut State),
    ) -> Result<(), Busy> {
        loop {
            ctx.check().map_err(Busy)?;
            if !closed(&state) {
                take(&mut state);
                return Ok(());
            }
            state = self
                .0
                .1
                .wait_timeout(state, ctx.left().min(TICK))
                .unwrap_or_else(PoisonError::into_inner)
                .0;
        }
    }

    pub fn read(&self, ctx: &Ctx) -> Result<Place, Busy> {
        self.enter(
            ctx,
            self.state(),
            |s| s.writing || s.waiting != 0,
            |s| s.readers += 1,
        )?;
        Ok(Place {
            gate: self.clone(),
            writes: false,
        })
    }

    pub fn write(&self, ctx: &Ctx) -> Result<Place, Busy> {
        let mut state = self.state();
        state.waiting += 1;
        let entered = self.enter(
            ctx,
            state,
            |s| s.writing || s.readers != 0,
            |s| s.writing = true,
        );
        self.state().waiting -= 1;
        self.0.1.notify_all();
        entered?;
        Ok(Place {
            gate: self.clone(),
            writes: true,
        })
    }
}

impl Drop for Place {
    fn drop(&mut self) {
        let mut state = self.gate.state();
        if self.writes {
            state.writing = false;
        } else {
            state.readers -= 1;
        }
        drop(state);
        self.gate.0.1.notify_all();
    }
}

#[test]
fn a_writer_waits_for_readers_and_a_wait_ends() {
    use std::time::Duration;
    let gate = Gate::default();
    let brief = || Ctx::lasting(Duration::from_millis(60));
    let (one, two) = (gate.read(&brief()).unwrap(), gate.read(&brief()).unwrap());
    assert!(gate.write(&brief()).is_err());
    drop((one, two));
    let writer = gate.write(&brief()).unwrap();
    assert!(gate.read(&brief()).is_err() && gate.write(&brief()).is_err());
    drop(writer);
    assert!(gate.read(&brief()).is_ok());
}
