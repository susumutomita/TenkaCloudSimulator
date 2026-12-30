use super::*;
use crate::{
    raw::json_object,
    store::{testing::db, write},
};
use rusqlite::params;
use serde_json::{Value, json};

const REGION: &str = "us-east-1";
const VPC: &str = "vpc-12345678";
const A: &str = "subnet-12345678";
const B: &str = "subnet-87654321";
const SG: &str = "sg-12345678";
const GROUP: &str = "private-group";

fn instance() -> Row {
    Row{service:"rds".into(),region:REGION.into(),kind:"dbInstance".into(),document:json_object(br#"{"Engine":"postgres","PubliclyAccessible":false,"DBSubnetGroup":{"DBSubnetGroupName":"private-group"},"VpcSecurityGroups":[{"VpcSecurityGroupId":"sg-12345678"}]}"#).unwrap(),..Default::default()}
}
fn seed_group(tx: &Transaction<'_>) {
    let group=Row{service:"rds".into(),region:REGION.into(),kind:"dbSubnetGroup".into(),name:GROUP.into(),id:GROUP.into(),arn:"arn:local:group".into(),seq:5,document:json_object(br#"{"Subnets":[{"SubnetIdentifier":"subnet-12345678"},{"SubnetIdentifier":"subnet-87654321"}]}"#).unwrap(),..Default::default()};
    write::insert_row(tx, &group).unwrap();
}
fn resource(tx: &Transaction<'_>, id: &str, kind: &str, mut doc: Value) {
    let kind = format!("AWS::EC2::{kind}");
    doc["Kind"] = json!(kind);
    doc["Region"] = json!(REGION);
    doc["ID"] = json!(id);
    doc["Revision"] = json!(1);
    let owner = doc["StackID"].as_str().unwrap_or("stack").to_owned();
    doc["StackID"] = json!(owner);
    tx.execute("INSERT OR REPLACE INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,?,?,?,?,1)",params![REGION,id,owner,kind,doc.to_string()]).unwrap();
}
fn seed(tx: &Transaction<'_>) {
    seed_group(tx);
    resource(tx, VPC, "VPC", json!({"CIDR":"10.80.0.0/16"}));
    resource(
        tx,
        A,
        "Subnet",
        json!({"VPCID":VPC,"AvailabilityZone":"us-east-1a","CIDR":"10.80.1.0/24"}),
    );
    resource(
        tx,
        B,
        "Subnet",
        json!({"VPCID":VPC,"AvailabilityZone":"us-east-1b","CIDR":"10.80.2.0/24"}),
    );
    resource(tx, SG, "SecurityGroup", json!({"VPCID":VPC}));
}
fn refused<T>(result: Result<T>) -> Failure {
    let Err(Error::Modeled(f)) = result else {
        panic!("expected modeled refusal")
    };
    assert_eq!(f.fault.kind, "validation");
    assert_eq!(f.code.as_deref(), Some("InvalidVPCNetworkStateFault"));
    f
}
#[test]
fn opt_in_only_for_private_standalone_writes() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    let base = instance();
    check(false, "CreateDBInstance", &tx, &base).unwrap();
    check(true, "StartDBInstance", &tx, &base).unwrap();
    for (k, v) in [
        ("Engine", Raw::String("mysql".into())),
        ("PubliclyAccessible", Raw::Bool(true)),
        ("PubliclyAccessible", Raw::Null),
        ("DBClusterIdentifier", Raw::Null),
    ] {
        let mut r = base.clone();
        r.document.insert(k.into(), v);
        check(true, "CreateDBInstance", &tx, &r).unwrap();
    }
    for op in [
        "CreateDBInstance",
        "ModifyDBInstance",
        "RestoreDBInstanceFromDBSnapshot",
    ] {
        let f = refused(check(true, op, &tx, &base));
        assert!(f.fault.message.contains("not present in this Region"));
    }
}

#[test]
fn exact_references_and_catalog_generation() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    seed_group(&tx);
    let mut row = instance();
    let refs = resolve(&tx, &row).unwrap();
    assert_eq!(refs.group_seq, 5);
    assert_eq!(refs.group_generation, 1);
    assert_eq!(refs.group_arn, "arn:local:group");
    assert_eq!(refs.subnet_ids, [A, B]);
    assert_eq!(refs.security_group_ids, [SG]);
    tx.execute("UPDATE aws_catalog_resources SET document=?",[r#"{"Subnets":[{"SubnetIdentifier":"subnet-12345678"},{"SubnetIdentifier":"subnet-12345678"}]}"#]).unwrap();
    assert!(
        refused(resolve(&tx, &row))
            .fault
            .message
            .contains("cannot be resolved")
    );
    let Some(Raw::Array(items)) = row.document.get_mut("VpcSecurityGroups") else {
        panic!()
    };
    items.push(items[0].clone());
    let Err(Error::Modeled(f)) = resolve(&tx, &row) else {
        panic!()
    };
    assert!(f.code.is_none());
    assert!(f.fault.message.contains("one to five distinct"));
}
#[test]
fn scoped_native_rows_and_route_isolation() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    seed(&tx);
    let row = instance();
    let before = tx.total_changes();
    check(true, "CreateDBInstance", &tx, &row).unwrap();
    assert_eq!(tx.total_changes(), before);
    let refs = resolve(&tx, &row).unwrap();
    resource(
        &tx,
        "other-route",
        "Route",
        json!({"VPCID":VPC,"RouteEnabled":true,"StackID":"peer"}),
    );
    resource(
        &tx,
        "route",
        "Route",
        json!({"VPCID":VPC,"RouteEnabled":false}),
    );
    validate(&tx, &refs).unwrap();
    resource(
        &tx,
        "route",
        "Route",
        json!({"VPCID":VPC,"RouteEnabled":true}),
    );
    refused(validate(&tx, &refs));
    resource(&tx, "route", "VPCGatewayAttachment", json!({"VPCID":VPC}));
    refused(validate(&tx, &refs));
    resource(
        &tx,
        "route",
        "VPCGatewayAttachment",
        json!({"VPCID":"other"}),
    );
    validate(&tx, &refs).unwrap();
    resource(
        &tx,
        SG,
        "SecurityGroup",
        json!({"VPCID":VPC,"StackID":"peer"}),
    );
    refused(check(true, "ModifyDBInstance", &tx, &row));
    tx.execute("DELETE FROM aws_ec2_network_resources WHERE id=?", [B])
        .unwrap();
    refused(validate(&tx, &refs));
}

#[test]
fn subnets_need_two_zones_and_a_containing_ipv4_prefix() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    seed(&tx);
    let refs = resolve(&tx, &instance()).unwrap();
    for (zone, public, cidr) in [
        ("us-east-1a", false, "10.80.2.0/24"),
        ("us-east-1b", true, "10.80.2.0/24"),
        ("us-east-1bb", false, "10.80.2.0/24"),
        ("us-west-1a", false, "10.80.2.0/24"),
        ("us-east-1b", false, "10.80.2.1/24"),
        ("us-east-1b", false, "10.80.0.0/15"),
        ("us-east-1b", false, "10.81.2.0/24"),
    ] {
        resource(
            &tx,
            B,
            "Subnet",
            json!({"VPCID":VPC,"CIDR":cidr,"AvailabilityZone":zone,"PublicIP":public}),
        );
        refused(validate(&tx, &refs));
    }
    tx.execute("INSERT INTO aws_ec2_cidr_blocks(region,id,vpc,subnet,block) VALUES(?,'assoc',?,'','10.81.0.0/16')",[REGION,VPC]).unwrap();
    validate(&tx, &refs).unwrap();
    tx.execute("UPDATE aws_ec2_cidr_blocks SET block='invalid'", [])
        .unwrap();
    assert!(matches!(validate(&tx, &refs), Err(Error::Store(_))));
}
#[test]
fn corrupt_identity_is_internal_even_after_a_route_refusal() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    seed(&tx);
    let refs = resolve(&tx, &instance()).unwrap();
    resource(&tx, "a", "Route", json!({"VPCID":VPC,"RouteEnabled":true}));
    resource(&tx, "z", "VPC", json!({"NativeDNSUpdates":1}));
    assert!(matches!(validate(&tx, &refs), Err(Error::Store(_))));
    tx.execute(
        "UPDATE aws_ec2_network_resources SET revision=2 WHERE id=?",
        [SG],
    )
    .unwrap();
    assert!(matches!(validate(&tx, &refs), Err(Error::Store(_))));
}

#[test]
fn native_acl_markers_must_agree_with_revision_and_rule_order() {
    let mut db = db();
    let tx = db.transaction().unwrap();
    seed(&tx);
    // Native VPCs share an owner across multiple isolated VPCs.
    tx.execute("UPDATE aws_ec2_network_resources SET stack_id='ec2:native',document=replace(document,'\"stack\"','\"ec2:native\"')",[]).unwrap();
    let refs = resolve(&tx, &instance()).unwrap();
    let entry = json!({"Rule":10,"Action":"allow","Protocol":"6","CIDR":"10.80.0.0/16","PortRange":{"From":5432,"To":5432}});
    let acl = json!({"ID":"acl","Kind":"AWS::EC2::NetworkAcl","Region":REGION,"StackID":"ec2:native","VPCID":VPC,"Revision":3,"NativeACLRules":{"Updates":2,"Entries":[entry]}});
    tx.execute("INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,'acl','ec2:native','AWS::EC2::NetworkAcl',?,3)",params![REGION,acl.to_string()]).unwrap();
    validate(&tx, &refs).unwrap();
    for cidr in ["10.80.0.1/16", "2001:0db8::/32", "2001:db8::1/32"] {
        let mut invalid = acl.clone();
        let entry = &mut invalid["NativeACLRules"]["Entries"][0];
        if cidr.contains(':') {
            entry["CIDR"] = json!("");
            entry["IPv6CIDR"] = json!(cidr);
        } else {
            entry["CIDR"] = json!(cidr);
        }
        tx.execute(
            "UPDATE aws_ec2_network_resources SET document=? WHERE id='acl'",
            [invalid.to_string()],
        )
        .unwrap();
        assert!(matches!(validate(&tx, &refs), Err(Error::Store(_))));
    }
    let mut duplicate = acl.clone();
    duplicate["NativeACLRules"]["Entries"] = json!([entry, entry]);
    tx.execute(
        "UPDATE aws_ec2_network_resources SET document=? WHERE id='acl'",
        [duplicate.to_string()],
    )
    .unwrap();
    assert!(matches!(validate(&tx, &refs), Err(Error::Store(_))));
    let mut stale = acl;
    stale["NativeACLRules"]["Updates"] = json!(1);
    tx.execute(
        "UPDATE aws_ec2_network_resources SET document=? WHERE id='acl'",
        [stale.to_string()],
    )
    .unwrap();
    assert!(matches!(validate(&tx, &refs), Err(Error::Store(_))));
}
