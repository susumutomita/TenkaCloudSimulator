//! The transport may attach a shared cancellation signal to each request.
//! Check it before opening the write and again after the last operation,
//! while dropping the transaction can still roll back every affected table.
use crate::store::{Error, Result};
use http::Request;
use rusqlite::{Connection, Transaction};
use std::sync::{
    Arc,
    atomic::{AtomicBool, Ordering},
};

#[derive(Clone, Default)]
pub struct Cancellation(Arc<AtomicBool>);
impl Cancellation {
    pub fn cancel(&self) {
        self.0.store(true, Ordering::Release);
    }
}

fn active(request: &Request<Vec<u8>>) -> Result<()> {
    if request
        .extensions()
        .get::<Cancellation>()
        .is_some_and(|flag| flag.0.load(Ordering::Acquire))
        || request
            .extensions()
            .get::<Arc<AtomicBool>>()
            .is_some_and(|flag| flag.load(Ordering::Acquire))
    {
        return Err(Error::Invalid("catalog request cancelled"));
    }
    Ok(())
}
pub(crate) fn begin<'a>(request: &Request<Vec<u8>>, db: &'a Connection) -> Result<Transaction<'a>> {
    active(request)?;
    Ok(db.unchecked_transaction()?)
}
pub(crate) fn commit(request: &Request<Vec<u8>>, tx: Transaction<'_>) -> Result<()> {
    active(request)?;
    Ok(tx.commit()?)
}

#[test]
fn cancellation_rolls_back_sequence_and_token_before_commit() {
    let db = crate::store::testing::db();
    let mut req = Request::new(vec![]);
    let flag = Cancellation::default();
    req.extensions_mut().insert(flag.clone());
    let tx = begin(&req, &db).unwrap();
    assert_eq!(crate::store::write::next_seq(&tx).unwrap(), 1);
    tx.execute(
        "INSERT INTO aws_catalog_idempotency VALUES('s','r','o','t','d','a',1)",
        [],
    )
    .unwrap();
    flag.cancel();
    assert!(commit(&req, tx).is_err());
    assert!(begin(&req, &db).is_err());
    assert!(db.is_autocommit());
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_idempotency", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    let tx = begin(&Request::new(vec![]), &db).unwrap();
    assert_eq!(crate::store::write::next_seq(&tx).unwrap(), 1);
}
