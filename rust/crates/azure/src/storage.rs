//! What the Azure Blob, Queue and Table services share.
use http::{Request, Response};
use tenka_sim_rules::azure::Refusal;

#[cfg(feature = "table")]
mod admit;
#[cfg(any(feature = "blob", feature = "queue"))]
pub(crate) mod date;
#[cfg(any(feature = "queue", feature = "table"))]
mod scoped;
#[cfg(any(feature = "blob", feature = "queue"))]
mod wire;
#[cfg(feature = "table")]
pub(crate) use admit::*;
#[cfg(any(feature = "queue", feature = "table"))]
pub(crate) use scoped::*;
#[cfg(any(feature = "blob", feature = "queue"))]
pub(crate) use wire::*;

pub(crate) type Input = Request<Vec<u8>>;
pub(crate) type Reply = Response<Vec<u8>>;
/// A refusal, or status 500 when the storage failed.
#[derive(Clone, Copy, Debug)]
pub struct Error {
    pub status: u16,
    pub code: &'static str,
    /// Empty for the usual text of the code.
    pub text: &'static str,
}
impl From<Refusal> for Error {
    fn from(r: Refusal) -> Self {
        because(r.status, r.code, r.text)
    }
}
pub(crate) const fn refuse(status: u16, code: &'static str) -> Error {
    because(status, code, "")
}
pub(crate) const fn because(status: u16, code: &'static str, text: &'static str) -> Error {
    Error { status, code, text }
}
pub type Result<T> = std::result::Result<T, Error>;
pub(crate) const INTERNAL: Error = refuse(500, "InternalError");
pub(crate) const QUERY: Error = refuse(400, "InvalidQueryParameterValue");
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
pub(crate) fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(INTERNAL) }
}

#[cfg(test)]
pub(crate) mod testing {
    #[cfg(any(feature = "queue", feature = "table"))]
    use super::{Input, Reply, Request};
    use rusqlite::Connection;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::{Host, Task};

    #[derive(Default)]
    struct Fixture(Cell<u8>);
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            1_800_000_000_000
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            self.0.set(self.0.get() + 1);
            bytes.fill(self.0.get());
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }
    /// An empty state with the account of the configuration.
    pub(crate) fn state() -> (Connection, impl Host) {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        let host = Fixture::default();
        let tx = db.transaction().unwrap();
        crate::schema::bind(&tx, &host).unwrap();
        tx.commit().unwrap();
        (db, host)
    }
    #[cfg(any(feature = "queue", feature = "table"))]
    pub(crate) fn fixture(
        version: &'static str,
        media: &'static str,
        handle: fn(&mut Connection, &dyn Host, &str, &Input) -> Reply,
    ) -> impl FnMut(&str, &str, &str, Option<&str>, u16) -> Reply {
        use crate::OWNER;
        use tenka_sim_rules::azure::ACCOUNT;

        let (mut db, host) = state();
        move |method, path, body, etag, want| {
            let mut request = Request::builder()
                .method(method)
                .uri(format!("/{ACCOUNT}/{path}"))
                .header("x-ms-version", version)
                .header("host", "localhost")
                .header(
                    "content-type",
                    if path == "$batch" {
                        "multipart/mixed; boundary=batch"
                    } else {
                        media
                    },
                );
            if let Some(tag) = etag {
                request = request.header("if-match", tag);
            }
            let r = request.body(body.as_bytes().to_vec()).unwrap();
            assert_eq!(handle(&mut db, &host, "other", &r).status(), 403);
            let reply = handle(&mut db, &host, &OWNER, &r);
            assert_eq!(reply.status(), want, "{method} {path}");
            reply
        }
    }
}
