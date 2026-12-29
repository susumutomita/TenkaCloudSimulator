use super::*;
use rusqlite::params;

const REGION: &str = "us-east-1";
const ACTOR: [&str; 3] = ["operator", "student", "operator"];
const KEY: &[u8; 32] = &[9; 32];
fn query(pairs: &[(&str, &str)]) -> Result<Query> {
    let mut fields = BTreeMap::<_, Vec<_>>::new();
    for (k, v) in pairs {
        fields.entry(k.to_string()).or_default().push(v.to_string());
    }
    parse(&fields)
}
#[test]
fn exact_and_subnet_selectors() {
    let exact = ("RouteTableId.1", "rtb-12345678");
    for (args, code) in [
        (vec![exact, exact], "InvalidRouteTableId.Malformed"),
        (
            vec![exact, ("MaxResults", "5")],
            "InvalidParameterCombination",
        ),
        (vec![("DryRun", "true")], "UnsupportedOperation"),
        (vec![("MaxResults", "05")], "InvalidMaxResults"),
        (vec![("NextToken", "")], "InvalidNextToken"),
        (
            vec![
                ("Filter.1.Name", "association.subnet-id"),
                ("Filter.1.Value.2", "subnet-12345678"),
            ],
            "InvalidParameterValue",
        ),
    ] {
        assert_eq!(query(&args).unwrap_err().code, code);
    }
    let filter = query(&[
        ("Filter.1.Name", "association.subnet-id"),
        ("Filter.1.Value.2", "subnet-12345678"),
        ("Filter.1.Value.1", "subnet-12345678"),
    ])
    .unwrap();
    assert_eq!(filter.subnets, ["subnet-12345678"]);
}

#[test]
fn regional_page_binds_actor_and_full_projection() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let empty = Query::default();
    assert_eq!(
        empty
            .read(&tx, REGION, || panic!("empty list has no token"), ACTOR)
            .unwrap(),
        "<routeTableSet></routeTableSet>"
    );
    let mut ids = Vec::new();
    for i in 1..=6 {
        let vpc = format!("vpc-{i:017x}");
        let id = store::main_id("rtb-", REGION, &vpc);
        let cidr = format!("10.{i}.0.0/16");
        for (kind, name, main, parent) in [
            (store::VPC, vpc.as_str(), id.as_str(), ""),
            (store::TABLE, id.as_str(), "", vpc.as_str()),
        ] {
            let doc = serde_json::json!({"ID":name,"Kind":kind,"Region":REGION,"StackID":store::NATIVE,"Revision":1,"CIDR":cidr,"MainRouteTableID":main,"VPCID":parent});
            tx.execute("INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,?,?,?,?,1)",params![REGION,name,store::NATIVE,kind,doc.to_string()]).unwrap();
        }
        ids.push(id);
    }
    ids.sort();
    let first = query(&[("MaxResults", "5")])
        .unwrap()
        .read(&tx, REGION, || Ok(KEY), ACTOR)
        .unwrap();
    let token = first
        .strip_prefix("<nextToken>")
        .unwrap()
        .split_once("</nextToken>")
        .unwrap()
        .0;
    assert_eq!(token.len(), 48);
    assert_eq!(first.matches("<main>true</main>").count(), 5);
    let next = query(&[("NextToken", token)]).unwrap();
    let last = next.read(&tx, REGION, || Ok(KEY), ACTOR).unwrap();
    assert_eq!(last.matches("<main>true</main>").count(), 1);
    assert!(last.contains(&ids[5]));
    let exact = query(&[("RouteTableId.1", &ids[5])]).unwrap();
    assert_eq!(
        exact
            .read(&tx, REGION, || panic!("exact lookup has no token"), ACTOR)
            .unwrap(),
        last
    );
    assert_eq!(
        next.read(&tx, REGION, || Ok(KEY), ["operator", "other", "operator"])
            .unwrap_err()
            .code,
        "InvalidNextToken"
    );
    assert_eq!(
        next.read(&tx, REGION, || Ok(&[8; 32]), ACTOR)
            .unwrap_err()
            .code,
        "InvalidNextToken"
    );
    tx.execute("INSERT INTO aws_ec2_cidr_blocks(region,id,vpc,subnet,block) VALUES(?, 'block','vpc-00000000000000001','','2001:db8::/56')",[REGION]).unwrap();
    assert!(
        empty
            .read(&tx, REGION, || Ok(KEY), ACTOR)
            .unwrap()
            .contains("<destinationIpv6CidrBlock>2001:db8::/56</destinationIpv6CidrBlock>")
    );
    assert_eq!(
        next.read(&tx, REGION, || Ok(KEY), ACTOR).unwrap_err().code,
        "InvalidNextToken"
    );
    tx.execute(
        "DELETE FROM aws_ec2_network_resources WHERE id=?",
        [&ids[0]],
    )
    .unwrap();
    assert_eq!(
        exact
            .read(&tx, REGION, || panic!("exact lookup has no token"), ACTOR)
            .unwrap_err()
            .status,
        500
    );
}
