//! What one message used so far, and the schema that it read.
use super::{
    Backend, MAX_TERMS, PER_TERM, Place, TRANSACTION, parse,
    statement::Statement,
    table::Table,
    types::{Source, Types},
    wire::{Refusal, Writer},
};
use crate::keyspaces::SERVICE;
use rusqlite::{Connection, OptionalExtension, Transaction};
use std::{
    cell::{Cell, RefCell},
    collections::BTreeMap,
    sync::Arc,
    time::Duration,
};
use tenka_sim_aws_catalog::{
    ports,
    store::{Row, read},
};

pub struct Work<'b, B: Backend> {
    pub backend: &'b B,
    pub place: &'b Place,
    pub caller: B::Caller,
    /// Bytes of the message and its answer.
    kept: Cell<usize>,
    /// Terms that the statements of the message may still have.
    terms: Cell<usize>,
    /// How long the message read the schema.
    looked: Cell<Duration>,
    /// The types of the keyspaces that the message names.
    types: RefCell<BTreeMap<String, Types>>,
    /// Tables by the action that is allowed on them.
    pub tables: RefCell<BTreeMap<(&'static str, String), Arc<Table>>>,
}

fn late() -> Refusal {
    Refusal::invalid(format!(
        "One statement or batch takes at most {} seconds in the simulator; nothing was changed.",
        TRANSACTION.as_secs()
    ))
}

impl<'b, B: Backend> Work<'b, B> {
    pub fn new(backend: &'b B, place: &'b Place, caller: B::Caller, kept: usize) -> Self {
        Self {
            backend,
            place,
            caller,
            kept: Cell::new(kept),
            terms: Cell::new(MAX_TERMS),
            looked: Cell::default(),
            types: RefCell::default(),
            tables: RefCell::default(),
        }
    }

    /// Count bytes that stay in memory until the client has read the answer.
    pub fn keep(&self, bytes: usize) -> Result<(), Refusal> {
        let kept = self.kept.get().saturating_add(bytes);
        self.kept.set(kept);
        if self.backend.holds(kept) {
            return Ok(());
        }
        Err(Refusal::held())
    }

    /// Check an answer, whole or so far. A transaction does it before it
    /// commits.
    pub fn written(&self, answer: &mut Writer) -> Result<(), Refusal> {
        answer.check()?;
        let more = answer.data.len() - answer.counted;
        answer.counted = answer.data.len();
        self.keep(2 * more) // rows are copied into the message
    }

    pub fn parse(&self, text: &[u8]) -> Result<Statement, Refusal> {
        let before = self.terms.get();
        let most = text.len().min(before);
        self.keep(most * PER_TERM)?;
        let (statement, left) = parse::statement(text, before)?;
        self.terms.set(left);
        // A word has one letter at least, so the text counted for more.
        let kept = self.kept.get() - (most - (before - left)) * PER_TERM;
        self.kept.set(kept);
        self.keep(0)?;
        Ok(statement)
    }

    /// Authorize an action, and name it when the identity may not do it.
    pub fn allow(&self, action: &str, resource: &str) -> Result<(), Refusal> {
        let action = format!("cassandra:{action}");
        if self.backend.allows(&self.caller, &action, resource) {
            return Ok(());
        }
        Err(Refusal::denied(format!(
            "The identity needs {action} on {resource}"
        )))
    }

    /// End a transaction whose time is over. A handler asks in every loop, and
    /// the error undoes everything.
    pub fn late(&self) -> Result<(), Refusal> {
        if self.backend.spent() {
            return Err(late());
        }
        Ok(())
    }

    /// The transaction of a statement or a batch on a table that still exists.
    pub fn owned<T>(
        &self,
        table: &Table,
        change: impl FnOnce(&Transaction<'_>) -> Result<T, Refusal>,
    ) -> Result<T, Refusal> {
        let owner = table.owner.as_ref().ok_or_else(Refusal::store)?;
        self.backend.turn(TRANSACTION, |db| {
            // The refusal is kept apart, so the transaction ends without it.
            let mut refusal = None;
            ports::owned(db, owner, |tx, _| {
                change(tx).map_err(|refused| {
                    refusal = Some(refused);
                    ports::Error::Gone
                })
            })
            .map_err(|error| refusal.unwrap_or_else(|| error.into()))
        })
    }

    /// Read a part of the schema in a transaction of its own, so the store is
    /// free between two parts. All of them together have the time of one
    /// statement. The wait for the store does not count.
    pub fn look<T>(
        &self,
        read: impl FnOnce(&Transaction<'_>) -> Result<T, Refusal>,
    ) -> Result<T, Refusal> {
        let looked = self.looked.get();
        self.backend.turn(TRANSACTION.saturating_sub(looked), |db| {
            let began = self.backend.elapsed();
            let tx = db.unchecked_transaction()?;
            let found = self.late().and_then(|()| read(&tx));
            let took = self.backend.elapsed().saturating_sub(began);
            self.looked.set(looked + took);
            found
        })
    }

    /// Use the types of a keyspace, which are made once for the message.
    pub fn typed<T>(
        &self,
        db: &Connection,
        keyspace: &str,
        make: impl FnOnce(&mut Types, &mut dyn Source) -> Result<T, Refusal>,
    ) -> Result<T, Refusal> {
        let mut types = self.types.borrow_mut();
        let types = types
            .entry(keyspace.to_owned())
            .or_insert_with(|| Types::of(keyspace));
        make(
            types,
            &mut Stored {
                work: self,
                db,
                keyspace,
            },
        )
    }

    /// Read a table or a type of which the statement keeps the names. They are
    /// counted before they are read. The parts of data types are counted when
    /// they are made.
    pub fn stored(
        &self,
        db: &Connection,
        kind: &str,
        keyspace: &str,
        name: &str,
    ) -> Result<Option<Row>, Refusal> {
        let region = self.place.region.as_str();
        let size = db
            .query_row(
                "SELECT octet_length(document) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND name=?",
                [SERVICE, region, kind, keyspace, name],
                |row| row.get::<_, i64>(0),
            )
            .optional()?;
        let Some(size) = size else {
            return Ok(None);
        };
        self.keep(usize::try_from(size).unwrap_or_default())?;
        Ok(Some(read::find_by(
            db, SERVICE, region, kind, keyspace, name, "name",
        )?))
    }
}

struct Stored<'w, 'b, B: Backend> {
    work: &'w Work<'b, B>,
    db: &'w Connection,
    keyspace: &'w str,
}
impl<B: Backend> Source for Stored<'_, '_, B> {
    fn load(&mut self, name: &str) -> Result<Option<Row>, Refusal> {
        self.work.late()?;
        self.work.stored(self.db, "type", self.keyspace, name)
    }
    fn keep(&mut self, bytes: usize) -> Result<(), Refusal> {
        self.work.keep(bytes)
    }
}
