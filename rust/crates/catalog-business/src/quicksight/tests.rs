use super::*;
use tenka_sim_aws_catalog::{
    Route,
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::Environment,
    value::Failure,
};

fn database() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    db
}

struct Caller {
    deny_pass: bool,
}
impl Policy for Caller {
    fn decide(&mut self, _: &str, action: &str, _: &str) -> std::result::Result<String, Failure> {
        Ok(if self.deny_pass && action == "quicksight:PassDataSet" {
            "explicit-deny"
        } else {
            "allowed"
        }
        .into())
    }
}

#[test]
fn definition_keeps_declared_order_and_checks_nested_columns() {
    let input = fields(json!({"Definition":{
        "DataSetIdentifierDeclarations":[
            {"Identifier":"b","DataSetArn":"second"},
            {"Identifier":"a","DataSetArn":"first"},
            {"Identifier":"c","DataSetArn":"second"}
        ],
        "Sheets":[{"SheetId":"id","Name":"Main","Visuals":[
            {"Column":{"DataSetIdentifier":"a","ColumnName":"missing"}}
        ]}]
    }}))
    .unwrap();
    let d = definition::parse(&input, "demo").unwrap();
    assert_eq!(d.sets, ["second", "first"]);
    let columns = std::collections::BTreeMap::from([(
        "a".into(),
        std::collections::BTreeSet::from(["amount".into()]),
    )]);
    let Err(Error::Modeled(e)) = definition::walk(d.raw, &columns, "Definition") else {
        panic!("missing column accepted")
    };
    assert_eq!(
        e.fault.message,
        "Definition.Sheets[0].Visuals[0].Column names column missing, which dataset identifier a does not have."
    );
}

#[test]
fn recovery_expiry_and_failed_replacement_share_one_transaction() {
    let db = database();
    let account = "000000000000";
    let arn = "arn:aws:quicksight:us-east-1:000000000000:dataset/sales";
    let physical = json!({"orders":{"S3Source":{
        "DataSourceArn":"arn:aws:quicksight:us-east-1:000000000000:datasource/orders",
        "InputColumns":[{"Name":"amount","Type":"STRING"}]
    }}});
    db.execute(
        "INSERT INTO aws_qs_data_sets(arn,region,id,name,source_arn,physical,columns,created_ms,updated_ms,seq)
         VALUES(?,'us-east-1','sales','sales','orders',?,'[\"amount\"]',0,0,1)",
        params![arn,physical.to_string()],
    ).unwrap();
    let service = tenka_sim_aws_catalog::load("quicksight").unwrap();
    let req = http::Request::new(vec![]);
    let call = |name: &str, day: i64, deny_pass: bool, extra: Value| {
        let Route::Declared { spec, .. } = service.route(name) else {
            panic!("unbound analysis")
        };
        let ctx = Context {
            service: &service,
            name,
            spec,
            request: &req,
            principal: "reader",
            endpoint: "us-east-1",
            region: "us-east-1".into(),
            caller_region: "us-east-1".into(),
            request_id: "rid",
        };
        let mut input = fields(extra).unwrap();
        input.insert("AnalysisId".into(), Raw::String("demo".into()));
        input.insert("AwsAccountId".into(), Raw::String(account.into()));
        let mut policy = Caller { deny_pass };
        let mut auth = Checks::new(&ctx, &input, account, &mut policy);
        let mut env = Environment {
            region: "us-east-1",
            account,
            principal: "reader",
            now: OffsetDateTime::UNIX_EPOCH + time::Duration::days(day),
            entropy: &mut |b: &mut [u8]| {
                b.fill(0);
                Ok(())
            },
        };
        let mut q = Lookup {
            rds: Default::default(),
            db: &db,
            call: &ctx,
            input: &input,
            env: &mut env,
            auth: &mut auth,
            owner: None,
            ancestor: None,
        };
        let mut out = Projection {
            call: &ctx,
            hooks: &mut (),
        };
        serve(&mut q, &Input::new(), &mut out)
    };
    let create = |dataset: &str| {
        json!({"Name":"Demo","Definition":{
            "DataSetIdentifierDeclarations":[{"Identifier":"a","DataSetArn":dataset}]
        }})
    };
    let count = || {
        db.query_row("SELECT count(*) FROM aws_qs_analyses", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap()
    };
    let Err(Error::Modeled(denied)) = call("CreateAnalysis", 0, true, create(arn)) else {
        panic!("missing pass grant")
    };
    assert_eq!(denied.fault.kind, "denied");
    assert_eq!(count(), 0);
    call("CreateAnalysis", 0, false, create(arn)).unwrap();
    call("DeleteAnalysis", 0, false, json!({})).unwrap();
    let v = call("DescribeAnalysisDefinition", 29, false, json!({})).unwrap();
    assert_eq!(text(&v, "ResourceStatus"), Some("DELETED"));
    assert!(call("RestoreAnalysis", 30, false, json!({})).is_err());
    assert!(call("CreateAnalysis", 30, false, create("absent")).is_err());
    assert_eq!(count(), 1);
    call("CreateAnalysis", 30, false, create(arn)).unwrap();
    call(
        "DeleteAnalysis",
        30,
        false,
        json!({"ForceDeleteWithoutRecovery":true}),
    )
    .unwrap();
    assert_eq!(count(), 0);
}

#[test]
fn group_removal_rolls_back_when_grant_cleanup_fails() {
    let db = database();
    let account = "000000000000";
    let group = "arn:aws:quicksight:us-east-1:000000000000:group/default/readers";
    let service = tenka_sim_aws_catalog::load("quicksight").unwrap();
    let req = http::Request::new(vec![]);
    let call = |name: &str| {
        let Route::Declared { spec, .. } = service.route(name) else {
            panic!("unbound group")
        };
        let ctx = Context {
            service: &service,
            name,
            spec,
            request: &req,
            principal: "reader",
            endpoint: "us-east-1",
            region: "us-east-1".into(),
            caller_region: "us-east-1".into(),
            request_id: "rid",
        };
        let input = fields(json!({
            "AwsAccountId":account,"Namespace":"default","GroupName":"readers"
        }))
        .unwrap();
        let mut policy = Caller { deny_pass: false };
        let mut auth = Checks::new(&ctx, &input, account, &mut policy);
        let mut env = Environment {
            region: "us-east-1",
            account,
            principal: "reader",
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut |b: &mut [u8]| {
                b.fill(0);
                Ok(())
            },
        };
        let mut q = Lookup {
            rds: Default::default(),
            db: &db,
            call: &ctx,
            input: &input,
            env: &mut env,
            auth: &mut auth,
            owner: None,
            ancestor: None,
        };
        let mut out = Projection {
            call: &ctx,
            hooks: &mut (),
        };
        serve(&mut q, &Input::new(), &mut out)
    };
    call("CreateGroup").unwrap();
    db.execute_batch(
        "INSERT INTO aws_qs_dashboards(arn,region,id,name,published,next_version,
          created_ms,updated_ms,published_ms,seq)
          VALUES('dash','us-east-1','dash','Sales',1,2,0,0,0,2);
         CREATE TRIGGER reject_cleanup BEFORE DELETE ON aws_qs_dashboard_grants
          BEGIN SELECT RAISE(ABORT,'cleanup failed'); END;",
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_qs_dashboard_grants(dashboard,principal,actions) VALUES('dash',?,?)",
        params![group, r#"["quicksight:DescribeDashboard"]"#],
    )
    .unwrap();
    let grants = || {
        db.query_row(
            "SELECT count(*) FROM aws_qs_dashboard_grants WHERE principal=?",
            [group],
            |r| r.get::<_, i64>(0),
        )
        .unwrap()
    };
    assert!(matches!(call("DeleteGroup"), Err(Error::Store(_))));
    call("DescribeGroup").unwrap();
    assert_eq!(grants(), 1);
    db.execute_batch("DROP TRIGGER reject_cleanup").unwrap();
    call("DeleteGroup").unwrap();
    assert_eq!(grants(), 0);
}
