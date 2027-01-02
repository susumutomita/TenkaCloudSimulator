use super::*;
use crate::store::{
    testing::db,
    write::{delete_row, insert_row},
};
fn sample() -> Row {
    Row {
        service: "mediaconvert".into(),
        region: "test".into(),
        arn: "arn:demo".into(),
        kind: "job".into(),
        generation: 1,
        seq: 1,
        ..Default::default()
    }
}
fn args(n: i64) -> Input {
    BTreeMap::from([
        ("clientToken".into(), Canonical::String("example".into())),
        ("n".into(), Canonical::Integer(n)),
    ])
}
#[test]
fn atomic_expiry_and_reuse() -> Result<()> {
    let mut db = db();
    let row = sample();
    let input = args(1);
    let intent = Intent::new(&row, "CreateJob", &input, "clientToken", None)?.unwrap();
    let tx = db.transaction()?;
    insert_row(&tx, &row)?;
    intent.record(&tx, 0)?;
    tx.rollback()?;
    let tx = db.transaction()?;
    assert_eq!(intent.create_replay(&tx, 0)?, Replay::Miss);
    insert_row(&tx, &row)?;
    intent.record(&tx, 0)?;
    tx.commit()?;
    let tx = db.transaction()?;
    assert_eq!(
        intent.create_replay(&tx, 59)?,
        Replay::Current(Box::new(row.clone()))
    );
    assert_eq!(intent.outcome(&tx, 59)?.as_deref(), Some("arn:demo"));
    assert_eq!(intent.outcome(&tx, 60)?, None);
    assert!(
        matches!(Intent::new(&row,"CreateJob",&args(2),"clientToken",None)?.unwrap().create_replay(&tx,59),Err(Error::Fault(f)) if f.kind=="mismatch")
    );
    delete_row(&tx, &row)?;
    assert!(matches!(intent.create_replay(&tx,59),Err(Error::Fault(f)) if f.kind=="conflict"));
    assert_eq!(intent.create_replay(&tx, 60)?, Replay::Miss);
    intent.record(&tx, 60)?;
    tx.rollback()?;
    Ok(())
}
#[test]
fn update_guard_and_global_budget() -> Result<()> {
    let mut db = db();
    let mut row = sample();
    row.service = "pcs".into();
    let input = args(1);
    let tx = db.transaction()?;
    let intent = Intent::new(&row, "Update", &input, "clientToken", None)?.unwrap();
    insert_row(&tx, &row)?;
    assert_eq!(intent.update_token(&tx, 1)?, Replay::Miss);
    assert_eq!(
        intent.update_token(&tx, 2)?,
        Replay::Current(Box::new(row.clone()))
    );
    let replacement = Row {
        arn: "other".into(),
        ..row.clone()
    };
    let e = Intent::new(&replacement, "Update", &input, "clientToken", None)?
        .unwrap()
        .update_token(&tx, 2)
        .unwrap_err();
    assert!(e.to_string().contains("another resource"));
    tx.execute_batch("WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i<10000) INSERT INTO aws_catalog_idempotency SELECT 'efs','test','CreateFileSystem',i,'','','0' FROM numbers;")?;
    assert!(matches!(intent.record(&tx,DAY+1),Err(Error::Fault(f)) if f.kind=="limit"));
    tx.rollback()?;
    Ok(())
}
#[test]
fn appflow_update_expires_sibling_operations_before_budget_check() -> Result<()> {
    let mut db = db();
    let row = Row {
        service: "appflow".into(),
        ..sample()
    };
    let tx = db.transaction()?;
    tx.execute_batch("INSERT INTO aws_catalog_idempotency VALUES ('appflow','x','CreateFlow','older','','',57600),('appflow','x','CreateFlow','live','','',57601),('efs','x','CreateFileSystem','legacy','','',0)")?;
    let input = args(1);
    let intent = Intent::new(&row, "UpdateFlow", &input, "clientToken", None)?.unwrap();
    assert_eq!(intent.update_token(&tx, DAY)?, Replay::Miss);
    let tokens:String=tx.query_row("select group_concat(token,',') from (select token from aws_catalog_idempotency order by token)",[],|r|r.get(0))?;
    assert_eq!(tokens, "example,live");
    Ok(())
}
#[test]
#[cfg(any(feature = "all-services", feature = "service-ec2"))]
fn ec2_input_marks_client_tokens_missing_the_trait() {
    let service = crate::load("ec2").unwrap();
    let model = service.model();
    for op in ["CreateVpcEndpoint", "CreateVpcEndpointServiceConfiguration"] {
        let s = &model.shapes[model.operations[op].input.as_ref().unwrap()];
        assert_eq!(member(false, s), None);
        assert_eq!(member(true, s), Some("ClientToken"));
    }
}
