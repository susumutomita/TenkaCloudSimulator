use super::*;
use crate::roles::store;
use std::time::Duration;
use tenka_sim_core::Task;

struct Fixture(u8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1700000000000 + i64::from(self.0)
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected spawn")
    }
    fn log(&self, _: &str) {}
}

const TRUST: &str = r#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}}"#;
const ALLOW: &str = r#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"ssm:GetParameter","Resource":"*"}}"#;
const DENY: &str = r#"{"Version":"2012-10-17","Statement":{"Effect":"Deny","Action":"ssm:GetParameter","Resource":"*"}}"#;

#[test]
fn customer_and_builtin_with_same_name_are_independent() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    crate::iam::bind(&tx, &Fixture(1)).unwrap();
    let builtin = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore";
    let pin = get(&tx, builtin)?;
    assert_eq!(pin.key, "/aws/AmazonSSMManagedInstanceCore");
    assert_eq!(delete(&tx, builtin).unwrap_err().code, "UnmodifiableEntity");
    assert_eq!(
        create_version(&tx, &Fixture(1), builtin, "", false)
            .unwrap_err()
            .code,
        "UnmodifiableEntity"
    );
    let local = create(&tx, &Fixture(2), &pin.name, "text", ALLOW)?;
    assert_eq!(list(&tx, "", 100)?, [local]);
    let role = store::create(&tx, &Fixture(3), "Reader", TRUST, "", 3600)?;
    let customer = rules::boundary_arn(&pin.name);
    for arn in [builtin, &customer] {
        attachment(&tx, &role, arn, true)?;
        attachment(&tx, &role, arn, true)?;
        assert_eq!(get(&tx, arn)?.attachments, 1);
    }
    assert_eq!(attached(&tx, &role, "", 1)?[0].arn, builtin);
    assert_eq!(
        attached(&tx, &role, &pin.key.to_ascii_lowercase(), 1)?[0].arn,
        customer
    );
    assert_eq!(delete(&tx, &customer).unwrap_err().code, "DeleteConflict");
    for arn in [&customer[..], builtin] {
        attachment(&tx, &role, arn, false)?;
        attachment(&tx, &role, arn, false)?;
    }
    let prior = get(&tx, &customer)?;
    delete(&tx, &customer)?;
    let replacement = create(&tx, &Fixture(4), &pin.name.to_ascii_lowercase(), "", ALLOW)?;
    assert_ne!(prior.id, replacement.id);
    assert_eq!(get(&tx, &customer).unwrap_err().code, "NoSuchEntity");
    assert_eq!(get(&tx, builtin)?, pin);
    store::delete(&tx, &role)?;
    store::create(&tx, &Fixture(5), "Reader", TRUST, "", 3600)?;
    assert_eq!(
        attachment(&tx, &role, &replacement.arn, true)
            .unwrap_err()
            .code,
        "NoSuchEntity"
    );
    Ok(())
}

#[test]
fn default_switch_rebuilds_both_consumers_or_rolls_back() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let p = create(&tx, &Fixture(1), "Shared", "", ALLOW)?;
    let role = store::create(&tx, &Fixture(2), "Alpha", TRUST, "", 3600)?;
    let mut bounded = store::create(&tx, &Fixture(3), "Beta", TRUST, "", 3600)?;
    attachment(&tx, &role, &p.arn, true)?;
    store::mutate(&tx, &bounded, "Grant", Some(ALLOW))?;
    store::set_boundary(&tx, &mut bounded, &p.arn)?;
    assert_eq!(get(&tx, &p.arn)?.boundaries, 1);
    let v2 = create_version(&tx, &Fixture(4), &p.arn, DENY, false)?;
    assert_eq!(v2.id, "v2");
    tx.execute_batch("CREATE TRIGGER ignored BEFORE UPDATE ON identity_policies WHEN new.name='Beta' BEGIN SELECT RAISE(IGNORE); END;")?;
    tx.commit()?;
    let tx = db.transaction()?;
    assert_eq!(
        set_default(&tx, &Fixture(5), &p.arn, &v2.id)
            .unwrap_err()
            .code,
        "ServiceFailure"
    );
    tx.rollback()?;
    let tx = db.transaction()?;
    let docs = |name: &str| {
        tx.query_row(
            "SELECT document FROM identity_policies WHERE name=?",
            [name],
            |r| r.get::<_, String>(0),
        )
    };
    assert!(version(&tx, &p.arn, "v1")?.is_default);
    for name in ["Alpha", "Beta"] {
        assert!(!docs(name)?.contains("Deny"))
    }
    tx.execute_batch("DROP TRIGGER ignored")?;
    set_default(&tx, &Fixture(6), &p.arn, "v2")?;
    for name in ["Alpha", "Beta"] {
        assert!(docs(name)?.contains("Deny"))
    }
    assert_eq!(
        delete_version(&tx, &Fixture(7), &p.arn, "v2")
            .unwrap_err()
            .code,
        "DeleteConflict"
    );
    delete_version(&tx, &Fixture(7), &p.arn, "v1")?;
    assert_eq!(
        create_version(&tx, &Fixture(8), &p.arn, ALLOW, true)?.id,
        "v3"
    );
    assert_eq!(versions(&tx, &p.arn)?.1.len(), 2);
    for name in ["Alpha", "Beta"] {
        assert!(!docs(name)?.contains("Deny"))
    }
    Ok(())
}

#[test]
fn detach_cannot_change_a_nondefault_document() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let p = create(&tx, &Fixture(1), "Shared", "", ALLOW)?;
    let role = store::create(&tx, &Fixture(2), "Reader", TRUST, "", 3600)?;
    attachment(&tx, &role, &p.arn, true)?;
    create_version(&tx, &Fixture(3), &p.arn, DENY, false)?;
    tx.execute_batch("CREATE TRIGGER changed AFTER DELETE ON aws_iam_role_managed_policies BEGIN UPDATE aws_iam_managed_policy_versions SET document=document||' ' WHERE version_number=2; END")?;
    tx.commit()?;
    let tx = db.transaction()?;
    assert_eq!(
        attachment(&tx, &role, &p.arn, false).unwrap_err().code,
        "ServiceFailure"
    );
    tx.rollback()?;
    let tx = db.transaction()?;
    assert_eq!(version(&tx, &p.arn, "v2")?.document, DENY);
    assert_eq!(get(&tx, &p.arn)?.attachments, 1);
    Ok(())
}
