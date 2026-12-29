use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};

#[derive(Default)]
struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
}
const REGION: &str = "us-east-1";
fn fields(pairs: &[(&str, &str)]) -> Fields {
    pairs
        .iter()
        .map(|(k, v)| (k.to_string(), vec![v.to_string()]))
        .collect()
}
#[test]
fn canonical_rules_and_terminal_denies() -> Result<()> {
    let id = "acl-00000001";
    let mut row = Network::acl(
        id.into(),
        REGION.into(),
        "vpc-11111111".into(),
        BTreeMap::new(),
    );
    let mut f = fields(&[
        ("NetworkAclId", id),
        ("RuleNumber", "23"),
        ("Egress", "false"),
        ("Protocol", "58"),
        ("RuleAction", "deny"),
        ("Ipv6CidrBlock", "2001:db8::7/64"),
        ("Icmp.Type", "-1"),
        ("Icmp.Code", "-1"),
    ]);
    assert!(entry::edit(&mut row, &parse(ADD, &f, &[])?)?);
    assert!(valid_rules(&row));
    assert_eq!(
        crate::parameters::wire::encode(&row.native_acl_rules),
        r#"{"Updates":1,"Entries":[{"Rule":23,"Protocol":"58","Action":"deny","Egress":false,"CIDR":"","IPv6CIDR":"2001:db8::/64","ICMP":{"Code":-1,"Type":-1}}]}"#
    );
    assert!(!entry::edit(&mut row, &parse(CHANGE, &f, &[])?)?);
    let mut xml = String::new();
    entry::xml(&mut xml, row.native_acl_rules.as_ref(), false, true);
    assert_eq!(xml.matches("<ruleNumber>").count(), 5);
    f.remove("Icmp.Code");
    assert_eq!(parse(ADD, &f, &[]).unwrap_err().code, "MissingParameter");
    f.insert("RuleNumber".into(), vec!["32767".into()]);
    assert_eq!(
        parse(ADD, &f, &[]).unwrap_err().code,
        "InvalidParameterValue"
    );
    row.revision += 1;
    assert!(!valid_rules(&row));
    Ok(())
}
#[test]
fn attached_receipt_and_generation_retries() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Clock::default();
    let policy = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
    let v = store::create(&tx, &host, REGION, "10.1.0.0/16", BTreeMap::new(), false)?;
    let run = |action: &str, pairs: &[(&str, &str)]| {
        parse(action, &fields(pairs), &[])?.apply(&tx, &host, REGION, &policy, true)
    };
    let create = || run(CREATE, &[("VpcId", &v.id), ("ClientToken", "first")]);
    let original = create()?;
    assert_eq!(create()?, original);
    let id: String = tx.query_row("SELECT acl_id FROM aws_ec2_network_acl_replay", [], |r| {
        r.get(0)
    })?;
    let edit = |op| {
        run(
            op,
            &[
                ("NetworkAclId", &id),
                ("RuleNumber", "11"),
                ("Egress", "true"),
                ("Protocol", "6"),
                ("RuleAction", "allow"),
                ("CidrBlock", "10.1.2.3/24"),
                ("PortRange.From", "443"),
                ("PortRange.To", "443"),
            ],
        )
    };
    edit(ADD)?;
    assert_eq!(edit(ADD).unwrap_err().code, "NetworkAclEntryAlreadyExists");
    assert!(create()?.contains("<cidrBlock>10.1.2.0/24</cidrBlock>"));
    let subnet = subnet::parse(
        "CreateSubnet",
        &fields(&[("VpcId", &v.id), ("CidrBlock", "10.1.2.0/24")]),
    )?;
    subnet.authorize(REGION, &policy)?;
    subnet.apply(&tx, &host, REGION, &policy)?;
    let (sub, first): (String, String) = tx.query_row(
        "SELECT subnet_id,association_id FROM aws_ec2_native_acl_associations",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    let link = |assoc: &str, target: &str| {
        run(LINK, &[("AssociationId", assoc), ("NetworkAclId", target)])
    };
    let second = subnet::acl::binding(REGION, &sub, 2);
    assert_eq!(
        link(&first, &id)?,
        format!("<newAssociationId>{second}</newAssociationId>")
    );
    let before = tx.total_changes();
    link(&first, &id)?;
    assert!(create()?.contains("attached-config-only"));
    assert_eq!(edit(CHANGE).unwrap_err().code, "DependencyViolation");
    let delete = || run(DELETE, &[("NetworkAclId", &id)]);
    assert_eq!(delete().unwrap_err().code, "DependencyViolation");
    let default = default_acl(REGION, &v.id);
    assert_eq!(
        link(&first, &default).unwrap_err().code,
        "InvalidAssociationID.NotFound"
    );
    assert_eq!(tx.total_changes(), before);
    link(&second, &default)?;
    let xml = run(
        LIST,
        &[
            ("Filter.1.Name", "association.subnet-id"),
            ("Filter.1.Value.1", &sub),
        ],
    )?;
    assert!(xml.contains(&default) && !xml.contains(&id));
    run(
        REMOVE,
        &[
            ("NetworkAclId", &id),
            ("RuleNumber", "11"),
            ("Egress", "true"),
        ],
    )?;
    delete()?;
    assert_eq!(create().unwrap_err().code, "InvalidNetworkAclID.NotFound");
    tx.commit()?;
    Ok(())
}
