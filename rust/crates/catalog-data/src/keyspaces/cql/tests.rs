//! What a comparison of answers does not show: the stored bytes, their order,
//! and a statement that stops at any point.
use super::{
    Backend, Message, Place, Proof, Refusal, Reply, Session,
    parse::statement,
    record::{Cell as Stored, Cursor, Record},
    table::{Column, Role},
    types::{Nowhere, Types},
    value::Env,
};
use rusqlite::Connection;
use std::{cell::Cell, collections::BTreeMap, time::Duration};
use tenka_sim_aws_catalog::{dispatch::Fields, value::Failure};

fn no_random(_: &mut [u8]) -> Result<(), Refusal> {
    Ok(())
}

/// Keys compare as bytes, so the bytes of each type have to follow the order
/// that Cassandra gives its values.
#[test]
fn keys_follow_the_order_of_their_values() {
    for (name, values) in [
        ("int", &["-2147483648", "-1", "0", "1", "2147483647"][..]),
        ("text", &["''", "'a'", "'a\0'", "'a\0b'", "'aa'", "'b'"]),
        (
            "double",
            &[
                "-Infinity",
                "-1.5",
                "-0.0",
                "0.0",
                "1e-300",
                "2",
                "Infinity",
                "NaN",
            ],
        ),
        (
            "varint",
            &[
                "-100000000000000000000",
                "-256",
                "-255",
                "-1",
                "0",
                "1",
                "255",
                "256",
                "100000000000000000000",
            ],
        ),
        (
            "decimal",
            &[
                "-1e20", "-12.5", "-12", "-0.001", "0", "0.001", "0.01", "12", "12.5", "1e20",
            ],
        ),
        ("date", &["'1969-12-31'", "'1970-01-01'", "'2026-12-24'"]),
        (
            "timestamp",
            &["'1969-12-31'", "0", "'2026-12-24 10:00:00.001+0000'"],
        ),
        (
            "timeuuid",
            &[
                "00000000-0001-1000-8000-000000000000",
                "ffffffff-0001-1000-8000-000000000000",
                "00000000-0002-1000-8080-000000000000",
                "00000000-0002-1000-8000-000000000000",
            ],
        ),
        (
            "uuid",
            &[
                "00000002-0000-1000-ffff-000000000000",
                "00000001-0001-1000-8000-000000000000",
                "00000001-0001-1000-8000-000000000001",
                "00000000-0000-4000-8000-000000000000",
                "00000001-0000-4000-8000-000000000000",
            ],
        ),
        ("frozen<list<int>>", &["[]", "[-1]", "[-1, 5]", "[0]"]),
        ("frozen<set<text>>", &["{'a'}", "{'b', 'a'}", "{'b'}"]),
        (
            "tuple<int, text>",
            &[
                "(null, null)",
                "(null, 'b')",
                "(1)",
                "(1, 'a')",
                "(2, null)",
            ],
        ),
        (
            "frozen<map<text, tinyint>>",
            &[
                "{}",
                "{'a': -1}",
                "{'a': 1}",
                "{'b': -1, 'b': 0}",
                "{'b': 1}",
            ],
        ),
    ] {
        let of = Types::of("shop").parse(name, &mut Nowhere).unwrap();
        for descending in [false, true] {
            let column = Column {
                name: "k".into(),
                of: of.clone(),
                role: Role::Clustering,
                descending,
                key: Some(0),
                index: 0,
            };
            let parts = values.iter().map(|value| {
                let text = format!("UPDATE t SET k = {value} WHERE k = 0");
                let (read, _) = statement(text.as_bytes(), 100).unwrap();
                let env = Env {
                    values: Vec::new(),
                    now: 0,
                    random: &no_random,
                };
                let term = read.sets[0].term.as_ref().unwrap();
                let value = of.value(term, &env).unwrap().unwrap();
                column.place(&value)
            });
            let parts = parts.collect::<Vec<_>>();
            for (pair, values) in parts.windows(2).zip(values.windows(2)) {
                assert_eq!(pair[0] > pair[1], descending, "{name}: {values:?}");
                assert!(!pair[1].starts_with(&pair[0]), "{name}: {values:?}");
            }
        }
    }
}

/// Both releases read the rows of a data directory.
#[test]
fn rows_keep_their_stored_form() {
    let row = Record {
        marked: true,
        expires: 300,
        keys: vec![b"k".to_vec(), Vec::new()],
        cells: BTreeMap::from([(
            2,
            Stored {
                expires: 0,
                value: vec![7; 130],
            },
        )]),
    };
    let stored = [&b"\x01\xac\x02\x01k\x00\x02\x00\x82\x01"[..], &[7; 130]].concat();
    assert_eq!(row.encode(), stored);
    assert_eq!(Record::decode(&stored, 2), Some(row));
    for end in 1..stored.len() {
        let cut = Record::decode(&stored[..end], 2);
        assert_eq!(cut.is_some(), end == 6, "{end} bytes"); // without the cell
    }
    let cursor = Cursor {
        left: 128,
        partition: b"p".to_vec(),
        clustering: b"c".to_vec(),
    };
    assert_eq!(cursor.encode(), b"\x80\x01\x01pc");
    assert_eq!(Cursor::decode(b"\x80\x01\x01pc").unwrap(), cursor);
    assert!(Cursor::decode(b"\x01\x05p").is_err());
}

struct Fake {
    db: Connection,
    /// How often the time of a statement is not over yet.
    checks: Cell<usize>,
    /// Bytes that the client may keep.
    most: usize,
}
impl Backend for Fake {
    type Caller = ();
    fn caller(&self) -> Option<()> {
        Some(())
    }
    fn allows(&self, (): &(), _: &str, _: &str) -> bool {
        true
    }
    fn sign_in(&mut self, _: Proof<'_>) -> bool {
        true
    }
    fn holds(&self, bytes: usize) -> bool {
        bytes <= self.most
    }
    fn turn<T>(
        &self,
        _: Duration,
        work: impl FnOnce(&Connection) -> Result<T, Refusal>,
    ) -> Result<T, Refusal> {
        work(&self.db)
    }
    fn spent(&self) -> bool {
        let left = self.checks.get();
        self.checks.set(left.saturating_sub(1));
        left == 0
    }
    fn operate(&self, (): &(), _: &str, _: Fields) -> Result<(), Failure> {
        unreachable!("no test changes the schema")
    }
    fn now(&self) -> i128 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), Refusal> {
        no_random(bytes)
    }
}
impl Fake {
    fn new() -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../../generated/schema/default.sql"))
            .unwrap();
        for (kind, parent, name, document) in [
            ("keyspace", "", "shop", "{}"),
            (
                "table",
                "shop",
                "a",
                r#"{"schemaDefinition":{"allColumns":[{"name":"p","type":"int"},{"name":"v","type":"text"}],"partitionKeys":[{"name":"p"}]}}"#,
            ),
        ] {
            db.execute(
                "INSERT INTO aws_catalog_resources VALUES('keyspaces','us-east-1',?1,?2,?3,?3,?1||?3,?4,'{}',1,1)",
                [kind, parent, name, document],
            )
            .unwrap();
        }
        Self {
            db,
            checks: Cell::new(usize::MAX),
            most: usize::MAX,
        }
    }
    fn rows(&self) -> i64 {
        let count = "SELECT COUNT(*) FROM aws_catalog_keyspaces_rows";
        self.db.query_row(count, [], |row| row.get(0)).unwrap()
    }
}

fn send(session: &mut Session, fake: &mut Fake, opcode: u8, body: &[u8]) -> Result<Reply, Refusal> {
    let message = Message {
        version: 4,
        opcode,
        body: body.to_vec(),
        kept: 0,
    };
    session.answer(fake, &message)
}
fn query(session: &mut Session, fake: &mut Fake, text: &str) -> Result<Reply, Refusal> {
    let size = (text.len() as u32).to_be_bytes();
    let body = [&size, text.as_bytes(), b"\x00\x06\x00"].concat();
    send(session, fake, 7, &body)
}

/// Wherever the time or the memory of a batch ends, it stores nothing.
#[test]
fn a_batch_that_stops_changes_nothing() {
    let mut fake = Fake::new();
    let mut session = Session::new(Place {
        region: "us-east-1".into(),
        account: "000000000000".into(),
    });
    send(
        &mut session,
        &mut fake,
        1,
        b"\0\x01\0\x0bCQL_VERSION\0\x053.4.4",
    )
    .unwrap();
    send(&mut session, &mut fake, 15, b"\0\0\0\x04\0u\0p").unwrap();
    let batch = "BEGIN BATCH INSERT INTO shop.a (p, v) VALUES (1, 'x'); INSERT INTO shop.a (p, v) VALUES (2, 'y'); APPLY BATCH";

    let mut stops = [0; 2];
    for (limit, text) in [
        (
            0,
            "One statement or batch takes at most 2 seconds in the simulator; nothing was changed.",
        ),
        (
            1,
            "The simulator keeps at most 128 MB of messages, schemas and answers for all clients together; nothing was changed.",
        ),
    ] {
        loop {
            match limit {
                0 => fake.checks.set(stops[0]),
                _ => fake.most = stops[1],
            }
            let Err(refusal) = query(&mut session, &mut fake, batch) else {
                break;
            };
            assert_eq!(refusal.text, text);
            assert_eq!(fake.rows(), 0, "after {stops:?}");
            stops[limit] += [1, 64][limit];
        }
        assert!(stops[limit] > 2, "{text}");
        assert_eq!(fake.rows(), 2);
        fake.db
            .execute("DELETE FROM aws_catalog_keyspaces_rows", [])
            .unwrap();
        fake.checks.set(usize::MAX);
    }
}
