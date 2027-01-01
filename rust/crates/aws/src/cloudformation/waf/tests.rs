use super::*;
use serde_json::json;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

const REGION: &str = "us-east-1";
const STAGE: &str = "arn:aws:apigateway:us-east-1::/restapis/123456abcd/stages/prod";

fn template() -> Value {
    let visibility = json!({"SampledRequestsEnabled":false,"CloudWatchMetricsEnabled":false,"MetricName":"Filter"});
    json!({"Scope":"REGIONAL","DefaultAction":{"Allow":{}},"VisibilityConfig":visibility,
 "Tags":[{"Key":"class","Value":"lab"}],
 "Rules":[{"Name":"Observe","Priority":"0","Action":{"Count":{}},"VisibilityConfig":visibility,
 "Statement":{"ByteMatchStatement":{"FieldToMatch":{"UriPath":{}},"PositionalConstraint":"ENDS_WITH","SearchString":"/config","TextTransformations":[{"Priority":"0","Type":"NONE"}]}}}]})
}
fn setup(tx: &Transaction<'_>, host: &Fixture) -> Result<Record> {
    tx.execute_batch(
        "INSERT INTO aws_cfn_stacks VALUES('us-east-1','lab','stack','{}');
 INSERT INTO aws_apigateway_apis VALUES('us-east-1','123456abcd','{}');
 INSERT INTO aws_apigateway_deployments VALUES('us-east-1','123456abcd','deployment','{}','{}');
 INSERT INTO aws_apigateway_stages VALUES('us-east-1','123456abcd','prod','deployment','{}');",
    )?;
    let mut record = Record {
        region: REGION.into(),
        name: "lab".into(),
        id: "stack".into(),
        ..Default::default()
    };
    let mut attrs = BTreeMap::new();
    let properties = template();
    let (physical_id, reference) = compile(host, &record, "Filter", ACL, &properties, &mut attrs)?;
    let (id, name) = store::acl_parts(REGION, &physical_id).unwrap();
    assert!(kind(ACL) && kind(ASSOCIATION));
    assert_eq!(reference, format!("{name}|{id}|REGIONAL"));
    assert_eq!(attrs["Filter.Arn"], physical_id);
    assert_eq!(attrs["Filter.Id"], id);
    assert_eq!(attrs["Filter.Capacity"], "2");
    assert_eq!(
        attrs["Filter.LabelNamespace"],
        format!("awswaf:000000000000:webacl:{name}:")
    );
    record.resources.push(Resource {
        logical_id: "Filter".into(),
        kind: ACL.into(),
        physical_id,
        properties,
        ..Default::default()
    });
    let properties = json!({"WebACLArn":attrs["Filter.Arn"],"ResourceArn":STAGE});
    let (physical_id, binding_ref) = compile(
        host,
        &record,
        "Binding",
        ASSOCIATION,
        &properties,
        &mut attrs,
    )?;
    assert_eq!(binding_ref, reference);
    assert_eq!(physical_id, STAGE);
    assert_eq!(host.0.load(Ordering::Relaxed), 1);
    record.resources.push(Resource {
        logical_id: "Binding".into(),
        kind: ASSOCIATION.into(),
        physical_id,
        properties,
        ..Default::default()
    });
    Ok(record)
}

#[test]
fn check_permissions_then_preserve_association_identity() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Fixture::default();
    let mut record = setup(&tx, &host)?;
    let denied = tenka_sim_core::policy::Identities::snapshot_in(&tx, "participant").unwrap();
    for deleting in [true, false] {
        let err = permissions(&denied, &record, &record.resources[1], deleting).unwrap_err();
        assert_eq!(
            err.1,
            format!("Identity policy does not allow apigateway:SetWebACL on {STAGE}.")
        );
    }
    create(&tx, &host, &mut record, 0)?;
    let arn = record.resources[0].physical_id.clone();
    // A native use that this stack does not declare prevents its deletion.
    store::associate(&tx, REGION, STAGE, &arn).unwrap();
    let mut unbound = record.clone();
    unbound.resources.pop();
    assert_eq!(
        free(&tx, &unbound).unwrap_err().1,
        format!(
            "{arn} is in use by {STAGE}, and this stack does not declare that use. Delete or detach that first."
        )
    );
    tx.execute_batch("SAVEPOINT occupied")?;
    assert_eq!(
        create(&tx, &host, &mut record, 1).unwrap_err().0,
        "AlreadyExistsException"
    );
    tx.execute_batch("ROLLBACK TO occupied; RELEASE occupied")?;
    store::disassociate(&tx, REGION, STAGE).unwrap();
    create(&tx, &host, &mut record, 1)?;
    check(&tx, &record, false)?;
    free(&tx, &record)?;
    store::disassociate(&tx, REGION, STAGE).unwrap();
    store::associate(&tx, REGION, STAGE, &arn).unwrap();
    assert_eq!(
        free(&tx, &record).unwrap_err().1,
        "The Web ACL association changed ownership."
    );
    assert!(remove(&tx, &record, &record.resources[1]).is_err());
    assert!(store::protecting(&tx, REGION, STAGE).unwrap().is_some());
    Ok(())
}

#[test]
fn native_lock_and_removal_postconditions() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Fixture::default();
    let mut record = setup(&tx, &host)?;
    create(&tx, &host, &mut record, 0)?;
    create(&tx, &host, &mut record, 1)?;
    check(&tx, &record, false)?;
    let (acl, token) = store::protecting(&tx, REGION, STAGE).unwrap().unwrap();
    assert_eq!(token, record.resources[0].state_parts["LockToken"]);
    assert_eq!(
        acl.rules[0]
            .statement
            .byte_match_statement
            .as_ref()
            .unwrap()
            .search_string,
        "L2NvbmZpZw=="
    );
    assert_eq!(store::tags(&tx, REGION, &acl.arn).unwrap()[0].value, "lab");
    let next = store::new_id(&host).unwrap();
    tx.execute("UPDATE aws_wafv2_acls SET lock_token=?", [next])?;
    assert_eq!(check(&tx, &record, false).unwrap_err().0, "InternalFailure");
    free(&tx, &record)?;
    for r in record.resources.iter().rev() {
        remove(&tx, &record, r)?
    }
    check(&tx, &record, true)?;
    for r in record.resources.iter().rev() {
        remove(&tx, &record, r)?
    }
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_cfn_waf_bindings", [], |row| row
            .get::<_, i64>(
            0
        ))?,
        0
    );
    Ok(())
}
