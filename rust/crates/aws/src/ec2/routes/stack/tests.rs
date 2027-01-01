use super::*;
use crate::{cfn::records::Record, ec2::gateway};
use serde_json::json;
const REGION: &str = "us-east-1";
const VPC: &str = "vpc-51653afe2a1eaec2f";
const SUBNET: &str = "subnet-cde621130fa2567a5";
const GW: &str = "igw-e65568d171226f8cd";
const TABLE: &str = "rtb-9296c971e68156faa";
const DEFAULT: &str = "route-3300f3ef73f3a7938";

fn populate(tx: &Transaction<'_>) {
    let doc = json!({"ID":"owner","Region":REGION,"Resources":[
        {"Type":"AWS::EC2::VPC","LogicalID":"Vpc","PhysicalID":VPC,"Properties":{"CidrBlock":"10.0.0.0/16"}},
        {"Type":"AWS::EC2::Subnet","LogicalID":"Subnet","PhysicalID":SUBNET,"Properties":{"VpcId":VPC,"CidrBlock":"10.0.0.0/24"}},
        {"Type":"AWS::EC2::InternetGateway","LogicalID":"Internet","PhysicalID":GW,"Properties":{}},
        {"Type":"AWS::EC2::VPCGatewayAttachment","LogicalID":"Link","PhysicalID":"vpc-gateway-attachment-ac7c07a5b83b26e3f","Properties":{"VpcId":VPC,"InternetGatewayId":GW}},
        {"Type":"AWS::EC2::RouteTable","LogicalID":"Table","PhysicalID":TABLE,"Properties":{"VpcId":VPC,"Tags":[{"Key":"Name","Value":"external"}]}},
        {"Type":ROUTE,"LogicalID":"Route","PhysicalID":DEFAULT,"Properties":{"RouteTableId":TABLE,"GatewayId":GW,"DestinationCidrBlock":"0.0.0.0/0"}},
        {"Type":ASSOCIATION,"LogicalID":"Association","PhysicalID":"rtbassoc-4f7244d790ae3a49c","Properties":{"RouteTableId":TABLE,"SubnetId":SUBNET}}
    ]});
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,'example','owner',?)",
        params![REGION, doc.to_string()],
    )
    .unwrap();
    let record: Record = serde_json::from_value(doc).unwrap();
    for member in &record.resources {
        let mut row = gateway::compile_network(&record, member).unwrap();
        assert_eq!(row.id, member.physical_id);
        if matches!(row.kind.as_str(), ROUTE | ASSOCIATION) {
            row.vpc_id = VPC.into();
        }
        tx.execute(
            "INSERT INTO aws_cfn_ownership VALUES('ec2-network:us-east-1',?,?,'owner')",
            [&row.kind, &row.id],
        )
        .unwrap();
        store::write(tx, &row, true).unwrap();
    }
}

#[test]
fn tables_merge_before_selection_and_require_boolean_route_state() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    populate(&tx);
    let list = || {
        let mut rows = vec![Table {
            id: "rtb-ffffffff".into(),
            ..Table::default()
        }];
        append(&tx, REGION, &mut rows)?;
        Ok::<_, crate::ec2::Failure>(rows)
    };
    let all = list().unwrap();
    assert_eq!(all.len(), 2);
    let t = &all[0];
    assert_eq!(t.id, TABLE);
    assert_eq!(t.tags["Name"], "external");
    assert_eq!(t.routes.len(), 1);
    assert_eq!(t.routes[0].gateway, GW);
    assert_eq!(t.routes[0].v4, "0.0.0.0/0");
    assert_eq!(t.associations.len(), 1);
    assert!(!t.associations[0].main);
    assert_eq!(t.associations[0].subnet, SUBNET);
    tx.execute("UPDATE aws_ec2_network_resources SET document=json_set(document,'$.RouteEnabled',json('false')) WHERE id=?",[DEFAULT]).unwrap();
    assert!(list().unwrap()[0].routes.is_empty());
    for change in [
        "json_set(document,'$.RouteEnabled',0)",
        "json_set(document,'$.RouteEnabled',NULL)",
        "json_set(document,'$.routeenabled',json('true'))",
        "json_remove(document,'$.RouteEnabled')",
    ] {
        tx.execute_batch("SAVEPOINT bad_flag").unwrap();
        tx.execute(
            &format!("UPDATE aws_ec2_network_resources SET document={change} WHERE id=?"),
            [DEFAULT],
        )
        .unwrap();
        assert!(list().is_err());
        tx.execute_batch("ROLLBACK TO bad_flag; RELEASE bad_flag")
            .unwrap();
    }
    tx.execute("DELETE FROM aws_cfn_ownership WHERE physical_id=?", [TABLE])
        .unwrap();
    assert!(list().is_err());
    tx.execute(
        "DELETE FROM aws_ec2_network_resources WHERE stack_id='owner'",
        [],
    )
    .unwrap();
    assert!(list().is_err());
}
