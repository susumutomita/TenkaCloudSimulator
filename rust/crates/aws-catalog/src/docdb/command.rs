use super::{B, Doc, Error, Fields, Result, Tx, bson, query::whole, work_error};
use rusqlite::{OptionalExtension, params};
use std::time::Duration;

pub fn writes(cmd: &str) -> Result<bool> {
    match cmd {
        "insert" | "update" | "delete" | "findAndModify" | "findandmodify" | "create" | "drop"
        | "dropDatabase" | "createIndexes" | "dropIndexes" => Ok(true),
        "find" | "count" | "distinct" | "aggregate" | "ping" | "endSessions" | "listDatabases"
        | "listCollections" | "listIndexes" | "getMore" | "killCursors" => Ok(false),
        _ => Err(Error(
            59,
            format!("no such command: '{cmd:.128}'. The simulator does not serve it."),
        )),
    }
}
fn concerns(f: &mut Fields, write: bool) -> Result<()> {
    if !write {
        let mut read = f.document("readConcern");
        let level = read.string("level");
        if !matches!(level, "" | "local" | "available" | "majority") {
            return Err(Error(
                303,
                format!("Feature not supported: read concern '{level:.64}'"),
            ));
        }
        f.check()?;
        return read.done();
    }
    let mut wc = f.document("writeConcern");
    let w = wc.any("w");
    wc.flag("j");
    wc.number("wtimeout", 0);
    if *w != B::None
        && !matches!(w,B::String(s) if s=="majority")
        && !matches!(whole(w), Some(0 | 1))
    {
        return Err(Error(
            96,
            r#"The 'writeConcern' can be 0, 1 or "majority": the simulator keeps one copy."#.into(),
        ));
    }
    f.check()?;
    wc.done()
}
impl Tx<'_> {
    pub(super) fn run(
        &mut self,
        cmd: &str,
        d: &Doc,
        retries: bool,
        available: impl FnOnce() -> Result<()>,
        mut holds: impl FnMut(usize) -> bool,
    ) -> Result<Vec<u8>> {
        let mut f = Fields::new(cmd, d);
        let write = writes(cmd)?;
        self.db = f.string("$db").into();
        let mut session = f.document("lsid");
        let id: &[u8] = match session.any("id") {
            B::Binary(_, b) => b,
            B::None => &[],
            _ => {
                session.fail("id");
                &[]
            }
        };
        f.any("comment");
        f.any("$readPreference");
        let txn = f.any("txnNumber");
        let number = whole(txn);
        if *txn != B::None && number.is_none() {
            f.fail("txnNumber")
        }
        let limit = f.number("maxTimeMS", 0);
        if limit > 0 {
            let end =
                (self.work.clock)() + Duration::from_millis(limit.min(i32::MAX.into()) as u64);
            self.work.deadline = Some(self.work.deadline.map_or(end, |v| v.min(end)))
        }
        f.check()?;
        session.done()?;
        concerns(&mut f, write)?;
        if (number.is_some() || f.has("lsid")) && id.len() != 16 {
            return Err(Error(
                2,
                "The field 'lsid' needs an id that is a UUID.".into(),
            ));
        }
        for opt in ["startTransaction", "autocommit"] {
            if *f.any(opt) != B::None {
                return Err(Error(303, "Feature not supported: transactions".into()));
            }
        }
        self.retrying = number.is_some();
        if self.retrying && (!write || !retries) {
            return Err(Error(301, "Retryable writes are not supported".into()));
        }
        let db = &self.db;
        if db.is_empty() || db.len() > 63 || db.contains(['/', '\\', '.', ' ', '"', '$', '\0']) {
            return Err(Error(73, format!("Invalid database name: '{db:.128}'")));
        }
        if write && matches!(db.as_str(), "admin" | "local" | "config") {
            return Err(Error(
                73,
                format!("The simulator has no database '{db}' to write to."),
            ));
        }
        available()?;
        let key = [self.principal.as_bytes(), &[0], id].concat();
        if let Some(n) = number
            && let Some(reply) = self.repeated(&key, n)?
        {
            return Ok(reply);
        }
        let mut response = match cmd {
            "insert" | "update" | "delete" | "findAndModify" | "findandmodify" => {
                self.write(cmd, &mut f)
            }
            "find" | "count" | "distinct" | "aggregate" => self.read(cmd, &mut f),
            "getMore" => self.get_more(&mut f),
            "killCursors" => self.kill(&mut f),
            _ => self.ddl(cmd, &mut f),
        }?;
        f.done()?;
        response.push(("ok".into(), B::Double(1.0)));
        let answer = bson::reply(&response)?;
        if self.work.exhausted()
            || self
                .work
                .deadline
                .is_some_and(|end| (self.work.clock)() >= end)
        {
            return Err(work_error());
        }
        if !holds(answer.len()) {
            return Err(Error(39,"The simulator keeps too much for its clients now. Send less at once, or read the replies first.".into()));
        }
        if let Some(n) = number {
            self.remember(&key, n, &answer)?
        }
        Ok(answer)
    }
    fn repeated(&self, key: &[u8], number: i64) -> Result<Option<Vec<u8>>> {
        let row = self
            .conn
            .query_row(
                "SELECT number,at_ms,reply FROM aws_docdb_writes WHERE owner=? AND session=?",
                params![self.owner, key],
                |r| {
                    Ok((
                        r.get::<_, i64>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, Vec<u8>>(2)?,
                    ))
                },
            )
            .optional()?;
        let Some((last, at, reply)) = row else {
            return Ok(None);
        };
        if number > last || self.now.saturating_sub(at) > 3600000 {
            return Ok(None);
        }
        if number < last {
            return Err(Error(
                225,
                "A newer write of the session was already executed.".into(),
            ));
        }
        if reply.is_empty() {
            return Err(Error(217,"The write was already executed, but its reply is larger than the 65536 bytes that the simulator remembers.".into()));
        }
        Ok(Some(reply))
    }
    fn remember(&self, key: &[u8], number: i64, answer: &[u8]) -> Result<()> {
        let answer = if answer.len() > 65536 {
            &[][..]
        } else {
            answer
        };
        self.conn.execute("INSERT INTO aws_docdb_writes(owner,session,number,at_ms,reply) VALUES(?,?,?,?,?) ON CONFLICT(owner,session) DO UPDATE SET number=excluded.number, at_ms=excluded.at_ms, reply=excluded.reply",params![self.owner,key,number,self.now,answer])?;
        self.conn.execute("DELETE FROM aws_docdb_writes WHERE owner=?1 AND session<>?4 AND session NOT IN (SELECT session FROM aws_docdb_writes WHERE owner=?1 AND at_ms>=?2 ORDER BY at_ms DESC LIMIT ?3)",params![self.owner,self.now.saturating_sub(3600000),100,key])?;
        Ok(())
    }
}

#[test]
fn invalid_namespace_precedes_cluster_liveness_and_retries_are_scoped() {
    let db = rusqlite::Connection::open_in_memory().unwrap();
    let mut t = Tx::test(&db, 7, "test");
    let ping = vec![
        ("ping".into(), B::Int(1)),
        ("$db".into(), B::String("invalid.db".into())),
    ];
    assert_eq!(
        t.run(
            "ping",
            &ping,
            false,
            || Err(Error(91, String::new())),
            |_| true
        )
        .unwrap_err()
        .0,
        73
    );
    let write = vec![
        ("insert".into(), B::String("items".into())),
        (
            "documents".into(),
            B::Array(vec![B::Doc(vec![("_id".into(), B::Int(1))])]),
        ),
        ("$db".into(), B::String("test".into())),
        (
            "lsid".into(),
            B::Doc(vec![("id".into(), B::Binary(4, vec![7; 16]))]),
        ),
        ("txnNumber".into(), B::Long(17)),
    ];
    let first = t.run("insert", &write, true, || Ok(()), |_| true).unwrap();
    assert_eq!(
        t.run("insert", &write, true, || Ok(()), |_| true).unwrap(),
        first
    );
    t.principal = "second";
    assert_ne!(
        t.run("insert", &write, true, || Ok(()), |_| true).unwrap(),
        first
    );
}
