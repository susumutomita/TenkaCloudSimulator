//! Local DocumentDB protocol and database commands.
mod aggregate;
pub mod bson;
mod query;
mod update;
use bson::{B, Doc};
use std::time::Duration;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Error(pub i32, pub String);
pub type Result<T> = std::result::Result<T, Error>;

fn work_error() -> Error {
    Error(39,"The simulator ended the command and changed nothing, because it reads or compares too much or takes too long. Select documents by _id, or send fewer operations at once.".into())
}

const MAX_WORK: usize = 64 << 20;
const MAX_DOCUMENT: usize = 1 << 20;
struct Work<'a> {
    clock: &'a dyn Fn() -> Duration,
    left: Option<usize>,
    checked: usize,
    deadline: Option<Duration>,
    projection: Option<usize>,
}
impl Default for Work<'_> {
    fn default() -> Self {
        Self {
            left: Some(MAX_WORK),
            checked: MAX_WORK,
            deadline: None,
            clock: &|| Duration::ZERO,
            projection: Some(MAX_DOCUMENT),
        }
    }
}
impl Work<'_> {
    fn spend(&mut self, n: usize) -> bool {
        self.left = self.left.and_then(|v| v.checked_sub(n));
        if let Some(left) = self.left
            && self.checked - left > 1 << 16
        {
            self.checked = left;
            if self
                .deadline
                .is_some_and(|deadline| (self.clock)() >= deadline)
            {
                self.left = None
            }
        }
        !self.exhausted()
    }
    fn exhausted(&self) -> bool {
        self.left.is_none()
    }
    fn weigh(&mut self, v: &B) -> bool {
        self.spend(1)
            && match v {
                B::String(s) | B::Regex(s, _) => self.spend(s.len()),
                B::Binary(_, b) => self.spend(b.len()),
                B::Doc(d) => d.iter().all(|(k, x)| self.spend(k.len()) && self.weigh(x)),
                B::Array(a) => a.iter().all(|x| self.weigh(x)),
                _ => true,
            }
    }
    fn reset_projection(&mut self) {
        self.projection = Some(MAX_DOCUMENT)
    }
    fn projection_spend(&mut self, n: usize) -> bool {
        self.projection = self.projection.and_then(|v| v.checked_sub(n));
        !self.projection_over()
    }
    fn projection_over(&self) -> bool {
        self.projection.is_none()
    }
}

fn storable(d: &Doc) -> Result<()> {
    fn check(v: &B) -> Result<()> {
        match v {
            B::Doc(d) => storable(d),
            B::Array(a) => a.iter().try_for_each(check),
            _ => Ok(()),
        }
    }
    for (k, v) in d {
        if k.starts_with('$') {
            return Err(Error(
                52,
                format!("The dollar ($) prefixed field '{k:.128}' is not valid for storage."),
            ));
        }
        check(v)?;
    }
    Ok(())
}
pub mod fields;
pub mod frame;
use fields::Fields;
mod command;
mod cursor;
mod ddl;
mod store;
pub use cursor::Cursors;
impl Error {
    pub fn internal() -> Self {
        Self(
            1,
            "The simulator could not use its store; nothing was changed.".into(),
        )
    }
    fn is_refusal(&self) -> bool {
        !matches!(self.0, 1 | 39)
    }
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::internal()
    }
}
struct Tx<'a> {
    conn: &'a rusqlite::Connection,
    owner: i64,
    db: String,
    now: i64,
    work: Work<'a>,
    usage: Option<store::Usage>,
    more: Doc,
    retrying: bool,
    principal: &'a str,
    port: &'a str,
    served: &'a dyn Fn(&str) -> bool,
    cursors: Cursors,
    after: cursor::After,
    entropy: Option<&'a mut dyn crate::generate::Entropy>,
}
impl<'a> Tx<'a> {
    fn random(&mut self, b: &mut [u8]) -> Result<()> {
        #[cfg(test)]
        if self.entropy.is_none() {
            b.fill(42);
            return Ok(());
        }
        self.entropy
            .as_mut()
            .ok_or_else(Error::internal)?
            .fill(b)
            .map_err(|_| Error::internal())
    }
    #[cfg(test)]
    fn test(conn: &'a rusqlite::Connection, owner: i64, db: &str) -> Self {
        conn.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        Self {
            conn,
            owner,
            db: db.into(),
            now: 1234,
            work: Work::default(),
            usage: None,
            more: vec![],
            retrying: false,
            principal: "tester",
            port: "test",
            served: &|_| true,
            cursors: Cursors::default(),
            after: cursor::After::Nothing,
            entropy: None,
        }
    }
}
mod read;
mod write;

use crate::{
    ports::Directory,
    rds::endpoints,
    store::{Row, read::find_arn},
};
pub use command::writes;
pub fn check_cluster(db: &rusqlite::Connection, owner: &Row, now: i64) -> Result<()> {
    let away = || Error(91, "The cluster has no available instance now.".into());
    let current = find_arn(db, "rds", &owner.arn).map_err(|_| away())?;
    if current.seq != owner.seq || !endpoints::serving(db, &current, now).map_err(|_| away())? {
        return Err(away());
    }
    Ok(())
}
pub struct Context<'a> {
    pub owner: &'a Row,
    pub now: i64,
    pub principal: &'a str,
    pub directory: &'a Directory,
    pub retries: bool,
    pub elapsed: &'a dyn Fn() -> Duration,
    pub random: &'a mut dyn FnMut(&mut [u8]) -> bool,
}
impl Context<'_> {
    pub fn execute(
        self,
        db: &rusqlite::Connection,
        cursors: &mut Cursors,
        message: &frame::Message,
        spent: impl Fn() -> bool,
        mut holds: impl FnMut(usize) -> bool,
    ) -> Result<Vec<u8>> {
        let tx = db.unchecked_transaction()?;
        let port = endpoints::port_id(self.owner);
        let served = |id: &str| {
            self.directory
                .endpoints
                .read()
                .is_ok_and(|list| list.iter().any(|v| v.id == id))
        };
        let mut rng = Random(self.random);
        let mut t = Tx {
            conn: db,
            owner: self.owner.seq,
            db: String::new(),
            now: self.now,
            work: Work {
                clock: self.elapsed,
                deadline: Some((self.elapsed)() + Duration::from_secs(2)),
                ..Work::default()
            },
            usage: None,
            more: vec![],
            retrying: false,
            principal: self.principal,
            port: &port,
            served: &served,
            cursors: std::mem::take(cursors),
            after: cursor::After::Nothing,
            entropy: Some(&mut rng),
        };
        let name = message.body.first().map_or("", |(k, _)| k);
        let answer = t.run(
            name,
            &message.body,
            self.retries,
            || check_cluster(&tx, self.owner, self.now),
            |n| holds(n + message.size),
        );
        let result = if spent() {
            Err(work_error())
        } else {
            answer.and_then(|reply| {
                tx.commit()?;
                t.finish();
                Ok(reply)
            })
        };
        *cursors = t.cursors;
        result
    }
}
struct Random<'a>(&'a mut dyn FnMut(&mut [u8]) -> bool);
impl crate::generate::Entropy for Random<'_> {
    fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
        anyhow::ensure!((self.0)(bytes), "local randomness unavailable");
        Ok(())
    }
}
