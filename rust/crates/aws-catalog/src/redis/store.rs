//! Redis data belongs to the cache row's unique sequence number. A command
//! or EXEC borrows the caller's transaction. A reply refusal rolls back one
//! command, while a latched failure rolls back the entire transaction.
#[cfg(test)]
mod tests;
mod value;
mod watch;
use rusqlite::{Connection, OptionalExtension, Params, params};
pub use value::Value;
pub use watch::{Key, Watcher, Watches};

pub const MAX_VALUE: usize = 1 << 20;
pub const CACHE_KEYS: i64 = 10_000;
pub const CACHE_BYTES: i64 = 16 << 20;
pub const STORED_KEYS: i64 = 40_000;
pub const STORED_BYTES: i64 = 64 << 20;
pub const MAX_WORK: usize = 32 << 20;
pub const WRONG_TYPE: &str = "WRONGTYPE Operation against a key holding the wrong kind of value";
const TOO_BIG: &str = "ERR The simulator holds at most 1 MB per key.";
const OOM: &str = "OOM command not allowed when used memory > 'maxmemory'.";

#[derive(Debug)]
pub enum Error {
    Time,
    Work,
    Reply,
    Stored,
    Sql(rusqlite::Error),
}

impl Error {
    pub fn reply(&self) -> &'static str {
        match self {
            Self::Time => {
                "ERR nothing was changed: in the simulator, a command or EXEC takes at most 2 seconds"
            }
            Self::Work => {
                "ERR nothing was changed: in the simulator, a command or EXEC reads and writes at most 32 MB of values"
            }
            Self::Reply => {
                "ERR nothing was changed: in the simulator, a command or EXEC replies with at most 64 MB, and the replies that clients have not read with at most 128 MB"
            }
            Self::Sql(_) | Self::Stored => {
                "ERR The simulator could not use its store; nothing was changed."
            }
        }
    }
}
impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Sql(err) => write!(f, "{err}"),
            Self::Stored => f.write_str("a stored value of a cache is damaged"),
            _ => f.write_str(&self.reply()[4..]),
        }
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Sql(err) => Some(err),
            _ => None,
        }
    }
}
impl From<rusqlite::Error> for Error {
    fn from(err: rusqlite::Error) -> Self {
        Self::Sql(err)
    }
}

#[derive(Clone, Copy)]
struct Usage {
    keys: i64,
    bytes: i64,
    all_keys: i64,
    all_bytes: i64,
}
impl Usage {
    fn used(self, keys: i64, bytes: i64) -> Option<Self> {
        Some(Self {
            keys: self.keys.checked_add(keys)?,
            bytes: self.bytes.checked_add(bytes)?,
            all_keys: self.all_keys.checked_add(keys)?,
            all_bytes: self.all_bytes.checked_add(bytes)?,
        })
    }
}

#[must_use]
pub struct Savepoint {
    usage: Option<Usage>,
    written: usize,
}

pub struct Tx<'a> {
    conn: &'a Connection,
    pub owner: i64,
    pub db: i64,
    pub now: i64,
    spent: &'a dyn Fn() -> bool,
    watches: &'a Watches,
    error: Option<Error>,
    work: usize,
    usage: Option<Usage>,
    expired: bool,
    written: Vec<Key>,
}
impl<'a> Tx<'a> {
    pub fn new(
        conn: &'a Connection,
        owner: i64,
        db: i64,
        now: i64,
        spent: &'a dyn Fn() -> bool,
        watches: &'a Watches,
    ) -> Self {
        Self {
            conn,
            owner,
            db,
            now,
            spent,
            watches,
            error: conn.is_autocommit().then_some(Error::Stored),
            work: 0,
            usage: None,
            expired: false,
            written: Vec::new(),
        }
    }
    pub fn fail(&mut self, error: Error) {
        if self.error.is_none() {
            self.error = Some(error);
        }
    }
    pub fn error(&self) -> Option<&Error> {
        self.error.as_ref()
    }
    pub fn over(&mut self) -> bool {
        if self.error.is_none() && (self.spent)() {
            self.fail(Error::Time);
        }
        self.error.is_some()
    }
    fn worked(&mut self, bytes: usize) {
        self.work = self.work.saturating_add(bytes);
        if self.work > MAX_WORK {
            self.fail(Error::Work);
        }
    }
    /// Call after flushing the reply buffer and before the caller commits.
    /// On any failure the caller must discard the buffer and roll back.
    pub fn tell(self) -> Result<(), Error> {
        if let Some(error) = self.error {
            return Err(error);
        }
        self.watches.tell(&self.written);
        Ok(())
    }

    fn row<T>(
        &mut self,
        query: &str,
        args: impl Params,
        read: impl FnOnce(&rusqlite::Row<'_>) -> rusqlite::Result<T>,
    ) -> Option<T> {
        if self.over() {
            return None;
        }
        match self.conn.query_row(query, args, read).optional() {
            Ok(row) => row,
            Err(e) => {
                self.fail(e.into());
                None
            }
        }
    }
    fn exec(&mut self, query: &str, args: impl Params) {
        if !self.over()
            && let Err(e) = self.conn.execute(query, args)
        {
            self.fail(e.into());
        }
    }

    pub fn look(&mut self, key: &Key) -> Option<Value> {
        let now = self.now;
        self.row("SELECT kind,expires_ms FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND (expires_ms IS NULL OR expires_ms>?)",
            params![key.owner,key.db,key.name,now],
            |row|Ok(Value{kind:row.get(0)?,stored:true,expires:row.get::<_,Option<i64>>(1)?.unwrap_or_default(),..Value::default()}))
    }
    pub fn get(&mut self, key: &[u8]) -> Option<Value> {
        let (owner, db, now) = (self.owner, self.db, self.now);
        let (kind,data,expires)=self.row("SELECT kind,value,expires_ms FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND (expires_ms IS NULL OR expires_ms>?)",
            params![owner,db,key,now],|row|Ok((row.get::<_,String>(0)?,row.get::<_,Vec<u8>>(1)?,row.get::<_,Option<i64>>(2)?)))?;
        self.worked(data.len());
        match Value::decode(&kind, &data) {
            Ok(mut value) => {
                value.expires = expires.unwrap_or_default();
                Some(value)
            }
            Err(e) => {
                self.fail(e);
                None
            }
        }
    }
    pub fn typed(&mut self, key: &[u8], kind: &str) -> Result<Value, &'static str> {
        match self.get(key) {
            None => Ok(Value {
                kind: kind.into(),
                ..Value::default()
            }),
            Some(v) if v.kind == kind => Ok(v),
            Some(_) => Err(WRONG_TYPE),
        }
    }

    /// Expired keys of idle caches must not consume global capacity. Perform
    /// this cleanup once before the first write's savepoint, even if refused.
    pub fn begin_write(&mut self) -> Savepoint {
        if !self.expired {
            let now = self.now;
            self.exec("DELETE FROM aws_catalog_redis WHERE expires_ms<=?", [now]);
            self.expired = true;
        }
        self.exec("SAVEPOINT command", []);
        Savepoint {
            usage: self.usage,
            written: self.written.len(),
        }
    }
    pub fn end_write(&mut self, before: Savepoint, refused: bool) {
        if refused {
            self.exec("ROLLBACK TO command", []);
            self.usage = before.usage;
            self.written.truncate(before.written);
        }
        self.exec("RELEASE command", []);
    }

    fn usage(&mut self) -> Option<Usage> {
        if self.usage.is_none() {
            self.usage=self.row(
                "SELECT coalesce(sum(owner=?1),0),coalesce(sum(CASE WHEN owner=?1 THEN size END),0),
                count(*),coalesce(sum(size),0) FROM aws_catalog_redis",[self.owner],
                |r|Ok(Usage{keys:r.get(0)?,bytes:r.get(1)?,all_keys:r.get(2)?,all_bytes:r.get(3)?}));
        }
        self.usage
    }
    pub fn put(&mut self, key: &[u8], value: &Value) -> Result<(), &'static str> {
        if value.empty() {
            self.remove(key);
            return Ok(());
        }
        let data = value.encode();
        let size = key.len() + data.len();
        if size > MAX_VALUE {
            return Err(TOO_BIG);
        }
        let Some(usage) = self.usage() else {
            return Ok(());
        };
        let (owner, db) = (self.owner, self.db);
        let previous = self.row(
            "SELECT size FROM aws_catalog_redis WHERE owner=? AND db=? AND key=?",
            params![owner, db, key],
            |r| r.get::<_, i64>(0),
        );
        let created = i64::from(previous.is_none());
        let Some(delta) = (size as i64).checked_sub(previous.unwrap_or_default()) else {
            self.fail(Error::Stored);
            return Ok(());
        };
        let Some(after) = usage.used(created, delta) else {
            self.fail(Error::Stored);
            return Ok(());
        };
        if delta > 0 && (after.bytes > CACHE_BYTES || after.all_bytes > STORED_BYTES)
            || created == 1 && (after.keys > CACHE_KEYS || after.all_keys > STORED_KEYS)
        {
            return Err(OOM);
        }
        self.usage = Some(after);
        self.worked(size);
        let expires = (value.expires != 0).then_some(value.expires);
        self.exec("INSERT INTO aws_catalog_redis(owner,db,key,kind,value,expires_ms,size) VALUES(?,?,?,?,?,?,?)
            ON CONFLICT(owner,db,key) DO UPDATE SET kind=excluded.kind,value=excluded.value,
            expires_ms=excluded.expires_ms,size=excluded.size",
            params![owner,db,key,value.kind,data,expires,size as i64]);
        self.written.push(self.key(key));
        Ok(())
    }

    pub fn remove(&mut self, key: &[u8]) -> bool {
        let (owner, db, now) = (self.owner, self.db, self.now);
        let Some(size)=self.row("DELETE FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND (expires_ms IS NULL OR expires_ms>?) RETURNING size",
            params![owner,db,key,now],|r|r.get::<_,i64>(0)) else{return false};
        if let Some(usage) = self.usage {
            self.usage = size.checked_neg().and_then(|delta| usage.used(-1, delta));
            if self.usage.is_none() {
                self.fail(Error::Stored);
            }
        }
        self.written.push(self.key(key));
        true
    }

    pub fn flush(&mut self, everything: bool) {
        self.usage = None;
        let (owner, db) = (self.owner, self.db);
        self.exec(
            "DELETE FROM aws_catalog_redis WHERE owner=? AND (db=? OR ?)",
            params![owner, db, everything],
        );
    }

    pub fn scan(
        &mut self,
        after: i64,
        limit: i64,
        mut each: impl FnMut(&mut Self, i64, &[u8], &str),
    ) {
        if self.over() {
            return;
        }
        let result = (|| -> rusqlite::Result<()> {
            let conn = self.conn;
            let mut stmt=conn.prepare("SELECT id,key,kind FROM aws_catalog_redis WHERE owner=? AND db=? AND id>? AND (expires_ms IS NULL OR expires_ms>?) ORDER BY id LIMIT ?")?;
            let mut rows = stmt.query(params![self.owner, self.db, after, self.now, limit])?;
            while let Some(row) = rows.next()? {
                if self.over() {
                    break;
                }
                each(
                    self,
                    row.get(0)?,
                    row.get_ref(1)?.as_blob()?,
                    row.get_ref(2)?.as_str()?,
                );
            }
            Ok(())
        })();
        if let Err(err) = result {
            self.fail(err.into());
        }
    }
}
