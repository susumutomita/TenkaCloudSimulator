//! What the Azure Queue and Table services share: one local account, one owner,
//! one transaction for each request.
use crate::OWNER;
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ACCOUNT, ENV};

pub(crate) type Input = Request<Vec<u8>>;
pub(crate) type Reply = Response<Vec<u8>>;
pub(crate) type Query = BTreeMap<String, String>;
#[derive(Clone, Copy, Debug)]
pub(crate) struct Error {
    pub status: u16,
    pub code: &'static str,
    /// Empty for the usual text of the code.
    #[cfg_attr(
        not(feature = "table"),
        expect(dead_code, reason = "Queue storage answers the code as the text")
    )]
    pub text: &'static str,
}
pub(crate) const fn refuse(status: u16, code: &'static str) -> Error {
    because(status, code, "")
}
pub(crate) const fn because(status: u16, code: &'static str, text: &'static str) -> Error {
    Error { status, code, text }
}
pub(crate) type Result<T> = std::result::Result<T, Error>;
pub(crate) const INTERNAL: Error = refuse(500, "InternalError");
pub(crate) const QUERY: Error = refuse(400, "InvalidQueryParameterValue");
pub(crate) const HEADER: Error = refuse(400, "InvalidHeaderValue");
pub(crate) const UNSUPPORTED: Error = refuse(501, "NotImplemented");
pub(crate) const QUOTA: Error = refuse(409, "QuotaExceeded");
pub(crate) const MISSING: Error = refuse(404, "ResourceNotFound");
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
pub(crate) fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(INTERNAL) }
}
pub(crate) fn empty(code: u16) -> Reply {
    Response::builder().status(code).body(vec![]).unwrap()
}
pub(crate) fn header<'a>(r: &'a Input, k: &str) -> Result<Option<&'a str>> {
    let mut all = r.headers().get_all(k).iter();
    let v = all
        .next()
        .map(|v| v.to_str().map_err(|_| HEADER))
        .transpose()?;
    if all.next().is_some() {
        return Err(HEADER);
    }
    Ok(v)
}
pub(crate) fn decode(s: &str) -> Result<String> {
    if s.match_indices('%').any(|(i, _)| {
        !s.as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|b| b.iter().all(u8::is_ascii_hexdigit))
    }) {
        return Err(QUERY);
    }
    percent_encoding::percent_decode_str(s)
        .decode_utf8()
        .map(|s| s.into_owned())
        .map_err(|_| QUERY)
}

pub(crate) fn query(raw: &str) -> Result<Query> {
    if raw.contains(';') {
        return Err(QUERY);
    }
    decode(raw)?;
    let mut q = Query::new();
    for (k, v) in form_urlencoded::parse(raw.as_bytes()) {
        if q.insert(k.into_owned(), v.into_owned()).is_some() {
            return Err(QUERY);
        }
    }
    Ok(q)
}
/// Check the account, its owner and the size, then run the operation.
/// It says whether its writes are kept.
pub(crate) fn admit(
    db: &mut Connection,
    actor: &str,
    r: &Input,
    service: &Service,
    run: impl FnOnce(&Transaction<'_>, &str, Query) -> Result<(Reply, bool)>,
) -> Result<Reply> {
    if actor != OWNER {
        return Err(refuse(403, "AuthorizationFailure"));
    }
    if header(r, "x-ms-version")? != Some(service.version) {
        return Err(service.wrong_version);
    }
    if r.body().len() > service.limit {
        return Err(refuse(413, "RequestBodyTooLarge"));
    }
    let (account, path) = r
        .uri()
        .path()
        .strip_prefix('/')
        .and_then(|s| s.split_once('/'))
        .ok_or(MISSING)?;
    if account != ACCOUNT {
        return Err(MISSING);
    }
    let q = query(r.uri().query().unwrap_or_default())?;
    let tx = db.transaction()?;
    let bound: bool = tx.query_row(
        &format!(
            "SELECT EXISTS(SELECT 1 FROM {}
             WHERE singleton=1 AND account=? AND environment=? AND owner=?)",
            service.scope
        ),
        [ACCOUNT, ENV, OWNER.get()],
        |row| row.get(0),
    )?;
    if !bound {
        return Err(INTERNAL);
    }
    let (out, keep) = run(&tx, path, q)?;
    if keep {
        tx.commit()?
    } else {
        tx.rollback()?
    }
    Ok(out)
}
pub(crate) struct Service {
    pub version: &'static str,
    pub wrong_version: Error,
    /// The table that binds the state to the account.
    pub scope: &'static str,
    /// The greatest body in bytes.
    pub limit: usize,
}
pub(crate) fn uuid(host: &dyn Host) -> Result<String> {
    let mut b = [0; 16];
    host.random(&mut b).map_err(|_| INTERNAL)?;
    b[6] = (b[6] & 15) | 64;
    b[8] = (b[8] & 63) | 128;
    Ok(format!(
        "{:08x}-{:04x}-{:04x}-{:04x}-{:012x}",
        u32::from_be_bytes(b[..4].try_into().unwrap()),
        u16::from_be_bytes([b[4], b[5]]),
        u16::from_be_bytes([b[6], b[7]]),
        u16::from_be_bytes([b[8], b[9]]),
        u128::from_be_bytes(b) & 0xffffffffffff
    ))
}

#[cfg(test)]
pub(crate) mod testing {
    use super::*;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::Task;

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
    pub(crate) fn fixture(
        version: &'static str,
        media: &'static str,
        handle: fn(&mut Connection, &dyn Host, &str, &Input) -> Reply,
    ) -> impl FnMut(&str, &str, &str, Option<&str>, u16) -> Reply {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        let host = Fixture::default();
        let tx = db.transaction().unwrap();
        crate::schema::bind(&tx, &host).unwrap();
        tx.commit().unwrap();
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
            let reply = handle(&mut db, &host, OWNER.get(), &r);
            assert_eq!(reply.status(), want, "{method} {path}");
            reply
        }
    }
}
