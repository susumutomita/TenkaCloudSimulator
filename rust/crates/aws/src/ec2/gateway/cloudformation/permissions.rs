//! IAM checks for explicit stack dependencies (stackNetworkPermissions).
use super::{ASSOCIATION, KIND, LINK, ROUTE, SUBNET, TABLE, VPC};
use crate::cfn::{
    Error, Result,
    records::{Record, Resource},
    store::authorize,
};
use tenka_sim_core::policy::Snapshot;

pub(crate) fn stack_permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let p = &r.properties;
    let text = |name: &str| p[name].as_str().unwrap_or_default();
    let arn =
        |kind: &str, id: &str| format!("arn:aws:ec2:{}:000000000000:{kind}/{id}", record.region);
    let kind = r.kind.as_str();
    let (create, remove, resource) = match kind {
        VPC => ("ec2:CreateVpc", "ec2:DeleteVpc", arn("vpc", &r.physical_id)),
        SUBNET => (
            "ec2:CreateSubnet",
            "ec2:DeleteSubnet",
            arn("subnet", &r.physical_id),
        ),
        KIND => (
            "ec2:CreateInternetGateway",
            "ec2:DeleteInternetGateway",
            arn("internet-gateway", &r.physical_id),
        ),
        LINK => (
            "ec2:AttachInternetGateway",
            "ec2:DetachInternetGateway",
            arn("internet-gateway", text("InternetGatewayId")),
        ),
        TABLE => (
            "ec2:CreateRouteTable",
            "ec2:DeleteRouteTable",
            arn("route-table", &r.physical_id),
        ),
        ROUTE => (
            "ec2:CreateRoute",
            "ec2:DeleteRoute",
            arn("route-table", text("RouteTableId")),
        ),
        ASSOCIATION => (
            "ec2:AssociateRouteTable",
            "ec2:DisassociateRouteTable",
            arn("route-table", text("RouteTableId")),
        ),
        "AWS::EC2::SecurityGroup" => (
            "ec2:CreateSecurityGroup",
            "ec2:DeleteSecurityGroup",
            arn("security-group", &r.physical_id),
        ),
        _ => return Err(Error::validation("unsupported network resource")),
    };
    let action = if deleting { remove } else { create };
    authorize(policy, action, &resource)?;
    let vpc = text("VpcId");
    if !vpc.is_empty() && (!deleting || kind == LINK) {
        authorize(policy, action, &arn("vpc", vpc))?;
    }
    if kind == ASSOCIATION {
        authorize(policy, action, &arn("subnet", text("SubnetId")))?;
    }
    if !deleting {
        let nonempty = |key: &str| p[key].as_array().is_some_and(|list| !list.is_empty());
        match kind {
            "AWS::EC2::SecurityGroup" if nonempty("SecurityGroupIngress") => {
                authorize(policy, "ec2:AuthorizeSecurityGroupIngress", &resource)?
            }
            VPC => authorize(policy, "ec2:ModifyVpcAttribute", &resource)?,
            SUBNET => authorize(policy, "ec2:ModifySubnetAttribute", &resource)?,
            _ => {}
        }
        if nonempty("Tags") {
            authorize(policy, "ec2:CreateTags", &resource)?;
        }
    }
    Ok(())
}

#[test]
fn attach_and_detach_require_both_gateway_and_vpc() {
    use serde_json::json;
    use tenka_sim_core::policy::{Identities, Policy};
    let mut db = crate::schema::test_db().unwrap();
    let mut ids = Identities::new(&mut db);
    let stack = Record {
        region: "us-east-1".into(),
        ..Record::default()
    };
    let mut link = Resource {
        kind: LINK.into(),
        properties: json!({"InternetGatewayId":"igw-12345678","VpcId":"vpc-01234567"}),
        ..Resource::default()
    };
    let granted=Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":["ec2:AttachInternetGateway","ec2:DetachInternetGateway"],"Resource":["arn:aws:ec2:us-east-1:000000000000:internet-gateway/igw-12345678","arn:aws:ec2:us-east-1:000000000000:vpc/vpc-01234567"]}}"#).unwrap();
    ids.create("network-reader", &granted).unwrap();
    let policy = ids.snapshot("network-reader").unwrap();
    for deleting in [false, true] {
        super::super::stack_permissions(&policy, &stack, &link, deleting).unwrap();
        for (key, id) in [
            ("VpcId", "vpc-00000000"),
            ("InternetGatewayId", "igw-00000000"),
        ] {
            let old = link.properties[key].take();
            link.properties[key] = id.into();
            let e = super::super::stack_permissions(&policy, &stack, &link, deleting).unwrap_err();
            assert_eq!(e.0, "AccessDenied");
            assert!(e.1.contains(id));
            link.properties[key] = old;
        }
    }
}
