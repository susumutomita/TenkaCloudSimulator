//! DescribeInstances reports CloudFormation's placement and persisted runtime
//! state. It never contacts a guest or infers readiness from stack status.
use super::{Failure, Result, store, xml::escape};
use crate::cfn::records::Record;
use rusqlite::{OptionalExtension, Transaction};
use std::fmt::Write;

const KIND: &str = "AWS::EC2::Instance";
pub(super) fn list(tx: &Transaction<'_>, region: &str, only: Option<&str>) -> Result<String> {
    let mut stmt=tx.prepare("SELECT o.physical_id,o.stack_id,s.document FROM aws_cfn_ownership o JOIN aws_cfn_stacks s ON s.id=o.stack_id WHERE o.namespace=? AND o.kind=? AND s.region=? ORDER BY o.physical_id LIMIT 1001")?;
    let mut rows = stmt.query([format!("ec2-instance:{region}").as_str(), KIND, region])?;
    let mut out = String::from("<reservationSet>");
    let runtime:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_ec2_instance_runtime')",[],|r|r.get(0))?;
    let mut count = 0;
    while let Some(row) = rows.next()? {
        count += 1;
        let id: String = row.get(0)?;
        let owner: String = row.get(1)?;
        let doc: String = row.get(2)?;
        let stack: Record = serde_json::from_str(&doc).map_err(|_| Failure::internal())?;
        if count > 1000 || stack.id != owner || stack.region != region {
            return Err(Failure::internal());
        }
        let mut hits = stack
            .resources
            .iter()
            .filter(|r| r.kind == KIND && r.physical_id == id);
        let entry = hits.next().ok_or_else(Failure::internal)?;
        if hits.next().is_some() {
            return Err(Failure::internal());
        }
        // Its stack has not asked for it yet.
        if entry.launch.is_empty() {
            continue;
        }
        let props = &entry.properties;
        let text = |key: &str| props[key].as_str().unwrap_or_default();
        let subnet = store::load(tx, region, text("SubnetId"))?;
        if subnet.stack_id != owner || subnet.kind != "AWS::EC2::Subnet" {
            return Err(Failure::internal());
        }
        let tags = crate::cfn::vpc::tags(&props["Tags"]).map_err(|_| Failure::internal())?;
        let groups = props["SecurityGroupIds"]
            .as_array()
            .ok_or_else(Failure::internal)?;
        let mut links = String::new();
        for key in groups {
            let group = store::load(tx, region, key.as_str().unwrap_or_default())?;
            if group.stack_id != owner
                || group.kind != "AWS::EC2::SecurityGroup"
                || group.vpc_id != subnet.vpc_id
            {
                return Err(Failure::internal());
            }
            let _ = write!(
                links,
                "<item><groupId>{}</groupId></item>",
                escape(&group.id)
            );
        }
        let saved = if runtime {
            tx.query_row("SELECT state FROM aws_ec2_instance_runtime WHERE region=? AND stack_id=? AND instance=?",[region,&owner,&id],|r|r.get::<_,String>(0)).optional()?
        } else {
            None
        };
        let state = saved
            .as_deref()
            .filter(|v| matches!(*v, "ready" | "launch_pending" | "seal_pending"))
            .unwrap_or("unknown");
        if only.is_some_and(|v| v != id) {
            continue;
        }
        let _ = write!(
            out,
            "<item><ownerId>000000000000</ownerId><instancesSet><item><instanceId>{}</instanceId><imageId>{}</imageId><instanceType>{}</instanceType><subnetId>{}</subnetId><vpcId>{}</vpcId><simulatorRuntimeState>{state}</simulatorRuntimeState><groupSet>{links}</groupSet><tagSet>",
            escape(&id),
            escape(text("ImageId")),
            escape(text("InstanceType")),
            escape(&subnet.id),
            escape(&subnet.vpc_id)
        );
        for (k, v) in tags {
            let _ = write!(
                out,
                "<item><key>{}</key><value>{}</value></item>",
                escape(&k),
                escape(&v)
            );
        }
        out.push_str("</tagSet></item></instancesSet></item>");
    }
    out.push_str("</reservationSet><vpcSet></vpcSet>");
    Ok(out)
}

#[test]
fn scoped_discovery_checks_placement_and_omits_launch_inputs() -> Result<()> {
    use rusqlite::params;
    use serde_json::json;
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let region = "us-east-1";
    let ns = "ec2-instance:us-east-1";
    let stack = "stack-one";
    let doc = json!({"ID":stack,"Region":region,"Resources":[{"Type":KIND,"PhysicalID":"i-one","Launch":"LIVE","Properties":{
        "SubnetId":"subnet-one","SecurityGroupIds":["sg-one"],"UserData":"private-data","ImageId":"ami-example","InstanceType":"t3.micro"}}]});
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,?,?,?)",
        params![region, "one", stack, doc.to_string()],
    )?;
    tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
        [ns, KIND, "i-one", stack],
    )?;
    for (id, kind) in [
        ("subnet-one", "AWS::EC2::Subnet"),
        ("sg-one", "AWS::EC2::SecurityGroup"),
    ] {
        let document = json!({"Region":region,"ID":id,"Kind":kind,"VPCID":"vpc-one","StackID":stack,"Revision":1});
        tx.execute("INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,?,?,?,?,1)",params![region,id,stack,kind,document.to_string()])?;
    }
    let xml = list(&tx, region, None)?;
    assert!(xml.contains("<instanceId>i-one</instanceId>"));
    assert!(xml.contains("<groupId>sg-one</groupId>"));
    assert!(!xml.contains("private-data") && !xml.contains(stack));
    assert_eq!(xml, list(&tx, region, Some("i-one"))?);
    assert_eq!(
        list(&tx, region, Some("i-two"))?,
        "<reservationSet></reservationSet><vpcSet></vpcSet>"
    );
    tx.execute(
        "DELETE FROM aws_ec2_network_resources WHERE id='sg-one'",
        [],
    )?;
    assert!(list(&tx, region, None).is_err());
    Ok(())
}

#[cfg(test)]
mod tests {
    use crate::{ec2, sdk::Session};
    use serde_json::json;
    use tenka_sim_core::{Host, Task};
    use tenka_sim_rules::handoff::{Scope, Target};

    struct Still;
    impl Host for Still {
        fn unix_millis(&self) -> i64 {
            0
        }
        fn elapsed(&self) -> std::time::Duration {
            std::time::Duration::ZERO
        }
        fn random(&self, _: &mut [u8]) -> Result<(), String> {
            unreachable!("a list makes nothing")
        }
        fn sleep(&self, _: std::time::Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }

    /// A page of the console has the session of its role, but signs nothing.
    #[test]
    fn the_console_of_an_instance_lists_it_in_its_region_only() {
        const REGION: &str = "us-east-1";
        let mut db = crate::schema::test_db().unwrap();
        let role = json!({"ID":"stack","Resources":[{"LogicalID":"Ann","PhysicalID":"Ann",
            "Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{}}}]});
        let policy = json!({"Version":"2012-10-17","Statement":[
            {"Effect":"Allow","Action":"ec2:DescribeInstances","Resource":"*"}]});
        for (sql, document) in [
            (
                "INSERT INTO aws_cfn_stacks VALUES ('us-east-1','Demo','stack',?)",
                role,
            ),
            ("INSERT INTO identity_policies VALUES ('Ann',?)", policy),
            (
                "INSERT INTO aws_cfn_ownership VALUES ('','AWS::IAM::Role','Ann',?)",
                json!("stack"),
            ),
        ] {
            let text = document.as_str().map_or(document.to_string(), Into::into);
            db.execute(sql, [text]).unwrap();
        }
        let session = Session::fixture(&db, "Ann", "team", i64::MAX);
        let scope = Scope {
            region: REGION.into(),
            target: Target::InstanceId("i-0123456789abcdef0".into()),
        };
        let mut ask = |region: &str, action: &str| {
            let request = http::Request::post("/")
                .header("content-type", "application/x-www-form-urlencoded")
                .header("x-simulator-service", "ec2")
                .header("x-simulator-region", region)
                .extension(session.clone())
                .body(format!("Action={action}&Version=2016-11-15").into_bytes())
                .unwrap();
            let key = Default::default();
            let pages = ec2::RoutePages {
                gateway_key: &key,
                key: &key,
                actor: ["Ann", "Ann", "participant"],
            };
            ec2::handle(
                &mut db,
                &Still,
                "Ann",
                Some(&scope),
                &request,
                &Default::default(),
                pages,
            )
            .status()
        };
        assert_eq!(ask(REGION, "DescribeInstances"), 200);
        assert_eq!(ask("us-west-2", "DescribeInstances"), 403);
        assert_eq!(ask(REGION, "DescribeVpcs"), 403);
    }
}
