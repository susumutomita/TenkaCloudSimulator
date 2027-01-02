use super::*;
use tenka_sim_aws_catalog::{
    Route,
    attach::Platform,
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

/// Denies one action and serves the objects that it holds.
#[derive(Default)]
struct World {
    deny: &'static str,
    objects: std::collections::BTreeMap<&'static str, &'static [u8]>,
    read: std::cell::RefCell<Vec<String>>,
}
struct Caller(&'static str);
impl Policy for Caller {
    fn decide(
        &mut self,
        _: &str,
        action: &str,
        resource: &str,
    ) -> std::result::Result<String, Failure> {
        let denied = self.0 == action || self.0 == resource;
        Ok(if denied { "explicit-deny" } else { "allowed" }.into())
    }
}
impl Platform for World {
    fn object(
        &self,
        _: &rusqlite::Transaction<'_>,
        _: &str,
        _: &str,
        key: &str,
        _: i64,
    ) -> std::result::Result<Option<Vec<u8>>, Failure> {
        self.read.borrow_mut().push(key.into());
        Ok(self.objects.get(key).map(|data| data.to_vec()))
    }
}

/// One operation of the account on a day.
fn ask(db: &Connection, world: &World, day: i64, name: &str, input: Value) -> Result<Fields> {
    let account = "000000000000";
    let service = tenka_sim_aws_catalog::load("quicksight").unwrap();
    let Route::Declared { spec, .. } = service.route(name) else {
        panic!("unbound operation")
    };
    let ctx = Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "reader",
        endpoint: "us-east-1",
        region: "us-east-1".into(),
        caller_region: "us-east-1".into(),
        request_id: "rid",
    };
    let mut input = fields(input).unwrap();
    input.insert("AwsAccountId".into(), Raw::String(account.into()));
    let mut policy = Caller(world.deny);
    let mut q = Lookup {
        rds: tenka_sim_aws_catalog::rds::Runtime {
            platform: Some(world),
            ..Default::default()
        },
        db,
        call: &ctx,
        input: &input,
        env: &mut Environment {
            region: "us-east-1",
            account,
            principal: "reader",
            now: OffsetDateTime::UNIX_EPOCH + time::Duration::days(day),
            entropy: &mut |b: &mut [u8]| {
                b.fill(0);
                Ok(())
            },
        },
        auth: &mut Checks::new(&ctx, &input, account, &mut policy),
        owner: None,
        ancestor: None,
    };
    let mut out = Projection {
        call: &ctx,
        hooks: &mut (),
    };
    serve(&mut q, &Input::new(), &mut out)
}
fn number(db: &Connection, sql: &str) -> i64 {
    db.query_row(sql, [], |r| r.get(0)).unwrap()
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
    let call = |name: &str, day: i64, deny_pass: bool, mut input: Value| {
        let world = World {
            deny: if deny_pass {
                "quicksight:PassDataSet"
            } else {
                ""
            },
            ..Default::default()
        };
        input["AnalysisId"] = json!("demo");
        ask(&db, &world, day, name, input)
    };
    let create = |dataset: &str| {
        json!({"Name":"Demo","Definition":{
            "DataSetIdentifierDeclarations":[{"Identifier":"a","DataSetArn":dataset}]
        }})
    };
    let count = || number(&db, "SELECT count(*) FROM aws_qs_analyses");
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
    let group = "arn:aws:quicksight:us-east-1:000000000000:group/default/readers";
    let call = |name: &str| {
        let input = json!({"Namespace":"default","GroupName":"readers"});
        ask(&db, &World::default(), 0, name, input)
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

const SOURCE: &str = "arn:aws:quicksight:us-east-1:000000000000:datasource/orders";
fn import(manifest: &'static str) -> (Connection, World, Value) {
    let db = database();
    db.execute(
        "INSERT INTO aws_qs_data_sources(arn,region,id,name,bucket,key,created_ms,updated_ms,seq)
         VALUES(?,'us-east-1','orders','Orders','sales','manifest',0,0,1)",
        [SOURCE],
    )
    .unwrap();
    let mut world = World::default();
    world.objects.insert("manifest", manifest.as_bytes());
    world.objects.insert("a.csv", b"h\n1\n\"2\n3\"\nx,y\n");
    let input = json!({"DataSetId":"set","Name":"Set","ImportMode":"SPICE","PhysicalTableMap":{
        "t":{"S3Source":{"DataSourceArn":SOURCE,"InputColumns":[{"Name":"c","Type":"STRING"}]}}
    }});
    (db, world, input)
}

#[test]
fn data_set_and_its_ingestion_are_stored_together_or_not_at_all() {
    let (db, world, input) = import(r#"{"fileLocations":[{"URIs":["s3://sales/a.csv"]}]}"#);
    db.execute_batch(
        "CREATE TRIGGER reject BEFORE INSERT ON aws_qs_ingestions
         BEGIN SELECT RAISE(ABORT,'full'); END;",
    )
    .unwrap();
    let create = || ask(&db, &world, 0, "CreateDataSet", input.clone());
    assert!(matches!(create(), Err(Error::Store(_))));
    assert_eq!(number(&db, "SELECT count(*) FROM aws_qs_data_sets"), 0);
    db.execute_batch("DROP TRIGGER reject").unwrap();
    create().unwrap();
    assert_eq!(
        number(
            &db,
            "SELECT total_rows*100+rows_ingested*10+rows_dropped FROM aws_qs_ingestions"
        ),
        221
    );
    // A failed refresh keeps the rows of the last completed one.
    let refresh = json!({"DataSetId":"set","IngestionId":"r1"});
    let again = || {
        ask(
            &db,
            &World::default(),
            1,
            "CreateIngestion",
            refresh.clone(),
        )
    };
    assert_eq!(text(&again().unwrap(), "IngestionStatus"), Some("FAILED"));
    assert_eq!(number(&db, "SELECT total_rows FROM aws_qs_data_sets"), 2);
    // Its ID stays taken when later imports have pushed it out of the history.
    db.execute("DELETE FROM aws_qs_ingestions WHERE id='r1'", [])
        .unwrap();
    assert!(
        matches!(again(), Err(Error::Modeled(e)) if e.code.as_deref() == Some("ResourceExistsException"))
    );
}

#[test]
fn nothing_is_read_before_every_permission_for_it() {
    let manifest = r#"{"fileLocations":[{"URIs":["s3://sales/a.csv","s3://sales/gone"]}]}"#;
    for (deny, read, reason) in [
        (
            "arn:aws:s3:::sales/manifest",
            &[] as &[&str],
            "the manifest",
        ),
        (
            "arn:aws:s3:::sales/gone",
            &["manifest"],
            "a file the manifest names (URI 2)",
        ),
    ] {
        let (db, mut world, input) = import(manifest);
        world.deny = deny;
        ask(&db, &world, 0, "CreateDataSet", input).unwrap();
        assert_eq!(*world.read.borrow(), read);
        let stored: String = db
            .query_row("SELECT error_message FROM aws_qs_ingestions", [], |r| {
                r.get(0)
            })
            .unwrap();
        assert_eq!(
            stored,
            format!("IAM evaluation of s3:GetObject on {reason}: explicit-deny.")
        );
    }
}

#[test]
fn delimited_records_follow_the_reference_reader() {
    for (text, expected) in [
        ("a,b\r\n\r\n\n\"c,\"\"d\",\n", "[1, 1] [4, 0]"),
        ("\"m\r\nn\",x\r", "[3, 1]"),
        ("a\r\r\n", "[2]"),
        ("\u{e9}\u{65e5},b", "[2, 1]"),
        (
            "a\n\u{e9},b\"",
            "[1] parse error on line 2, column 5: bare \" in non-quoted-field",
        ),
        (
            "\"m\nn\" ,x",
            "record on line 1; parse error on line 2, column 2: extraneous or missing \" in quoted-field",
        ),
        (
            "\"open\n\r",
            "parse error on line 1, column 7: extraneous or missing \" in quoted-field",
        ),
    ] {
        let records: Vec<_> = delimited::Records::new(text, ',')
            .map(|r| r.map_or_else(|err| err, |fields| format!("{fields:?}")))
            .collect();
        assert_eq!(records.join(" "), expected, "{text:?}");
    }
}

#[test]
fn manifest_members_repeat_and_data_set_settings_win() {
    let read = |manifest: &str, settings: Value| {
        manifest::files(Some(manifest.as_bytes()), &fields(settings).unwrap())
    };
    let plain = r#"{"fileLocations":[{"URIs":["s3://sales/a"]}]}"#;
    let twice = r#"{"FileLocations":[{"URIs":["s3://sales/a","s3://sales/b"]}],"fileLocation\u017f":[{"uris":[null]}],
        "globalUploadSettings":{"delimiter":";"},"globalUploadSettings":{"format":"TSV","containsHeader":"false"}} "#;
    assert_eq!(
        read(twice, json!({"ContainsHeader":true})),
        read(plain, json!({"Delimiter":";"}))
    );
    assert_ne!(
        read(twice, json!({})),
        read(plain, json!({"Delimiter":";"}))
    );
    for bad in [
        "",
        "[]",
        "{}x",
        r#"{"fileLocations":[{"URIs":[1]}],"fileLocations":null}"#,
        r#"{"globalUploadSettings":{"x":[1e999]}}"#,
    ] {
        let refusal = read(bad, json!({})).unwrap_err();
        assert!(
            refusal.message.starts_with("The manifest is not a JSON"),
            "{bad}"
        );
    }
}
