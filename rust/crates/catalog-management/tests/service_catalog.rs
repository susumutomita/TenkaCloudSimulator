use rusqlite::{Connection, Transaction};
use sc::{Error, LocalTemplates, Request};
use serde_json::{Value, json};
use std::cell::Cell;
use tenka_sim_catalog_management::servicecatalog as sc;

const REGION: &str = "us-east-1";
const PORT: &str = "port-0000000000001";
const BODY: &str = r#"{"Resources":{"Example":{"Type":"AWS::S3::Bucket"}}}"#;
struct Local {
    reads: Cell<u32>,
    valid: bool,
}
impl LocalTemplates for Local {
    fn object(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        limit: usize,
    ) -> Result<String, Error> {
        assert!(!tx.is_autocommit());
        assert_eq!(
            (region, bucket, key, limit),
            (REGION, "templates", "practice.json", 51200)
        );
        self.reads.set(self.reads.get() + 1);
        Ok(BODY.into())
    }
    fn validate(&self, body: &str) -> Result<(), Error> {
        assert_eq!(body, BODY);
        if self.valid {
            Ok(())
        } else {
            Err(Error::InvalidParametersException)
        }
    }
}
fn setup(db: &Connection) -> rusqlite::Result<()> {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    db.execute_batch("PRAGMA foreign_keys=ON")?;
    let arn = format!("arn:aws:catalog:{REGION}:000000000000:portfolio/{PORT}");
    let doc = json!({"Id":PORT,"ARN":arn,"DisplayName":"Demo","ProviderName":"Local","CreatedTime":"2025-01-01T00:00:00Z"});
    db.execute("INSERT INTO aws_catalog_resources VALUES('servicecatalog',?,'portfolio','',?,'Demo',?,?,'{}',1,1)",[REGION,PORT,&arn,&doc.to_string()])?;
    Ok(())
}
fn product(name: &str) -> Value {
    json!({"Name":name,"Owner":"Team","ProductType":"CLOUD_FORMATION_TEMPLATE","IdempotencyToken":name,"Tags":[{"Key":"tier","Value":"test"}],
 "ProvisioningArtifactParameters":{"Name":"v1","Info":{"LoadTemplateFromURL":"https://templates.s3.amazonaws.com/practice.json"}}})
}
fn run(q: &mut Request<'_>, db: &mut Connection, op: &str, input: Value) -> Result<Value, Error> {
    let tx = db.transaction()?;
    let out = q.run(&tx, op, &input)?;
    tx.commit()?;
    Ok(out)
}
fn generator() -> impl FnMut() -> Result<[u8; 13], Error> {
    let mut n = 0;
    move || {
        n += 1;
        Ok([n; 13])
    }
}
fn request<'a>(
    random: &'a mut dyn FnMut() -> Result<[u8; 13], Error>,
    local: &'a Local,
) -> Request<'a> {
    Request {
        region: REGION,
        account: "000000000000",
        principal: "practice",
        busy: &|_, _| false,
        now_ms: 1750000000123,
        random,
        allowed: &|a, r| {
            a.starts_with("servicecatalog:")
                && (r == "*" || r.starts_with("arn:aws:catalog:us-east-1:000000000000:"))
        },
        templates: local,
    }
}
#[test]
fn versions_and_links_survive_restart_then_delete_in_order() -> Result<(), Error> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    setup(&db)?;
    let local = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    let created = run(&mut q, &mut db, "CreateProduct", product("Demo"))?;
    assert_eq!(
        run(&mut q, &mut db, "CreateProduct", product("Demo"))?,
        created
    );
    let id = &created["ProductViewDetail"]["ProductViewSummary"]["ProductId"];
    let v1 = &created["ProvisioningArtifactDetail"]["Id"];
    let mut changed = product("Demo");
    changed["Owner"] = json!("Changed");
    assert_eq!(
        run(&mut q, &mut db, "CreateProduct", changed),
        Err(Error::InvalidParametersException)
    );
    let tags = json!([{"Key":"tier","Value":"local"}]);
    let updated = run(
        &mut q,
        &mut db,
        "UpdateProduct",
        json!({"Id":id,"Description":"Example","AddTags":tags}),
    )?;
    assert_eq!(updated["Tags"], tags);
    let doc: String = db.query_row("SELECT document FROM aws_sc_products", [], |r| r.get(0))?;
    assert_eq!(doc, r#"{"Owner":"Team","Description":"Example"}"#);
    let input = json!({"ProductId":id,"IdempotencyToken":"new","Parameters":{"Name":"v2","Info":{"LoadTemplateFromURL":"https://s3.us-east-1.amazonaws.com/templates/practice.json"}}});
    let version = run(&mut q, &mut db, "CreateProvisioningArtifact", input.clone())?;
    let v2 = &version["ProvisioningArtifactDetail"]["Id"];
    assert_eq!(
        run(&mut q, &mut db, "CreateProvisioningArtifact", input)?,
        version
    );
    assert_eq!(local.reads.get(), 2);
    run(
        &mut q,
        &mut db,
        "UpdateProvisioningArtifact",
        json!({"ProductId":id,"ProvisioningArtifactId":v1,"Active":false,"Guidance":"DEPRECATED"}),
    )?;
    let link = json!({"PortfolioId":PORT,"ProductId":id});
    for _ in 0..2 {
        run(
            &mut q,
            &mut db,
            "AssociateProductWithPortfolio",
            link.clone(),
        )?;
    }
    for (op, target) in [
        ("DeletePortfolio", json!(PORT)),
        ("DeleteProduct", id.clone()),
    ] {
        assert_eq!(
            run(&mut q, &mut db, op, json!({"Id":target})),
            Err(Error::ResourceInUseException)
        );
    }
    drop(db);
    let mut db = Connection::open(file.path())?;
    db.execute_batch("PRAGMA foreign_keys=ON")?;
    let admin = run(
        &mut q,
        &mut db,
        "DescribeProductAsAdmin",
        json!({"Name":"Demo"}),
    )?;
    assert_eq!(admin["ProvisioningArtifactSummaries"][1]["Id"], *v2);
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "SearchProductsAsAdmin",
            json!({"PortfolioId":PORT})
        )?["ProductViewDetails"][0],
        admin["ProductViewDetail"]
    );
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "ListPortfoliosForProduct",
            json!({"ProductId":id})
        )?["PortfolioDetails"][0]["Id"],
        PORT
    );
    let listed = run(
        &mut q,
        &mut db,
        "ListProvisioningArtifacts",
        json!({"ProductId":id}),
    )?;
    assert_eq!(listed["ProvisioningArtifactDetails"][0]["Active"], false);
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "DescribeProvisioningArtifact",
            json!({"ProductName":"Demo","ProvisioningArtifactName":"v2","Verbose":true})
        )?,
        version
    );
    run(&mut q, &mut db, "DisassociateProductFromPortfolio", link)?;
    let remove = |version: &Value| json!({"ProductId":id,"ProvisioningArtifactId":version});
    run(&mut q, &mut db, "DeleteProvisioningArtifact", remove(v1))?;
    assert_eq!(
        run(&mut q, &mut db, "DeleteProvisioningArtifact", remove(v2)),
        Err(Error::InvalidParametersException)
    );
    run(&mut q, &mut db, "DeleteProduct", json!({"Id":id}))?;
    run(&mut q, &mut db, "DeletePortfolio", json!({"Id":PORT}))?;
    for table in [
        "aws_sc_products",
        "aws_sc_artifacts",
        "aws_sc_tokens",
        "aws_sc_portfolio_products",
        "aws_catalog_resources",
    ] {
        assert_eq!(
            db.query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r
                .get::<_, i64>(0))?,
            0
        );
    }
    Ok(())
}
#[test]
fn rejected_or_interrupted_changes_leave_no_partial_product() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    let local = Local {
        reads: Cell::new(0),
        valid: false,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    let mut wrong = product("Demo");
    wrong["ProvisioningArtifactParameters"]["Info"]["LoadTemplateFromURL"] =
        json!("https://templates.s3.us-west-2.amazonaws.com/practice.json");
    assert_eq!(
        run(&mut q, &mut db, "CreateProduct", wrong),
        Err(Error::InvalidParametersException)
    );
    assert_eq!(local.reads.get(), 0);
    assert_eq!(
        run(&mut q, &mut db, "CreateProduct", product("Demo")),
        Err(Error::InvalidParametersException)
    );
    assert_eq!(local.reads.get(), 1);
    let valid = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut q = request(&mut random, &valid);
    let abandoned = db.transaction()?;
    q.run(&abandoned, "CreateProduct", &product("Demo"))?;
    drop(abandoned);
    db.execute_batch("CREATE TRIGGER stop_token BEFORE INSERT ON aws_sc_tokens BEGIN SELECT RAISE(ABORT,'interrupted'); END;")?;
    assert_eq!(
        run(&mut q, &mut db, "CreateProduct", product("Demo")),
        Err(Error::Internal)
    );
    assert_eq!(
        run(&mut q, &mut db, "SearchProductsAsAdmin", json!({}))?,
        json!({"ProductViewDetails":[]})
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_sc_artifacts", [], |r| r
            .get::<_, i64>(0))?,
        0
    );
    q.allowed = &|_, _| false;
    assert_eq!(
        run(&mut q, &mut db, "CreateProduct", product("Demo")),
        Err(Error::AccessDeniedException)
    );
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "DescribeProductAsAdmin",
            json!({"Name":"Missing"})
        ),
        Err(Error::AccessDeniedException)
    );
    assert_eq!(valid.reads.get(), 2);
    Ok(())
}
#[test]
fn paged_search_is_scoped_to_portfolio_and_region() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    let local = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    for name in ["First", "Second"] {
        run(&mut q, &mut db, "CreateProduct", product(name))?;
    }
    let op = "SearchProductsAsAdmin";
    let first = run(&mut q, &mut db, op, json!({"PageSize":1}))?;
    let token = &first["NextPageToken"];
    assert_eq!(
        run(&mut q, &mut db, op, json!({"PageToken":token}))?["ProductViewDetails"][0]["ProductViewSummary"]
            ["Name"],
        "Second"
    );
    assert_eq!(
        run(
            &mut q,
            &mut db,
            op,
            json!({"PageToken":token,"PortfolioId":PORT})
        ),
        Err(Error::InvalidParametersException)
    );
    q.region = "us-west-2";
    assert_eq!(
        run(&mut q, &mut db, op, json!({"PageToken":token})),
        Err(Error::InvalidParametersException)
    );
    assert_eq!(
        run(&mut q, &mut db, op, json!({}))?,
        json!({"ProductViewDetails":[]})
    );
    Ok(())
}

#[test]
fn portfolio_delete_respects_existing_principals_and_product_tag_limits() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    db.execute("INSERT INTO aws_sc_principals(portfolio,principal_arn,principal_type) SELECT arn,'arn:aws:iam::000000000000:user/practice','IAM' FROM aws_catalog_resources WHERE id=?",[PORT])?;
    let local = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    assert_eq!(
        run(&mut q, &mut db, "DeletePortfolio", json!({"Id":PORT})),
        Err(Error::ResourceInUseException)
    );
    let created = run(&mut q, &mut db, "CreateProduct", product("Exercise"))?;
    let id = &created["ProductViewDetail"]["ProductViewSummary"]["ProductId"];
    let tags = (0..20)
        .map(|i| json!({"Key":format!("key{i}"),"Value":"v"}))
        .collect::<Vec<_>>();
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "UpdateProduct",
            json!({"Id":id,"Name":"Discard","AddTags":tags})
        ),
        Err(Error::InvalidParametersException)
    );
    let saved = run(&mut q, &mut db, "DescribeProductAsAdmin", json!({"Id":id}))?;
    assert_eq!(saved["ProductViewDetail"], created["ProductViewDetail"]);
    assert_eq!(saved["Tags"], created["Tags"]);
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "SearchProductsAsAdmin",
            json!({"PortfolioId":PORT})
        )?,
        json!({"ProductViewDetails":[]})
    );
    Ok(())
}

const ADD: &str = "AssociatePrincipalWithPortfolio";
const REMOVE: &str = "DisassociatePrincipalFromPortfolio";
const LIST: &str = "ListPrincipalsForPortfolio";

#[test]
fn product_visibility_tracks_portfolio_grants() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    let local = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    let product = run(&mut q, &mut db, "CreateProduct", product("Demo"))?;
    let id = &product["ProductViewDetail"]["ProductViewSummary"]["ProductId"];
    run(
        &mut q,
        &mut db,
        "AssociateProductWithPortfolio",
        json!({"PortfolioId":PORT,"ProductId":id}),
    )?;
    let key = json!({"Id":id});
    let describe = "DescribeProduct";
    let exact = json!({"PortfolioId":PORT,"PrincipalARN":"arn:aws:iam::000000000000:user/other","PrincipalType":"IAM"});
    let pattern = json!({"PortfolioId":PORT,"PrincipalARN":"arn:aws:iam:::role/prac?t*","PrincipalType":"IAM_PATTERN"});
    run(&mut q, &mut db, ADD, exact.clone())?;
    assert_eq!(
        run(&mut q, &mut db, describe, key.clone()),
        Err(Error::ResourceNotFoundException)
    );
    for _ in 0..2 {
        run(&mut q, &mut db, ADD, pattern.clone())?;
    }
    let page = run(
        &mut q,
        &mut db,
        LIST,
        json!({"PortfolioId":PORT,"PageSize":1}),
    )?;
    let next = run(
        &mut q,
        &mut db,
        LIST,
        json!({"PortfolioId":PORT,"PageToken":page["NextPageToken"]}),
    )?;
    assert_eq!(next["Principals"].as_array().unwrap().len(), 1);
    assert_eq!(
        next["Principals"][0]["PrincipalARN"],
        pattern["PrincipalARN"]
    );
    for name in ["practice", "pracXt", "other"] {
        q.principal = name;
        let view = run(&mut q, &mut db, describe, key.clone())?;
        assert_eq!(view["ProductViewSummary"]["HasDefaultPath"], true);
        assert_eq!(view["ProvisioningArtifacts"][0]["Name"], "v1");
    }
    q.principal = "pracXXt";
    assert_eq!(
        run(&mut q, &mut db, "ListLaunchPaths", json!({"ProductId":id}))?,
        json!({"LaunchPathSummaries":[]})
    );
    run(&mut q, &mut db, REMOVE, pattern)?;
    run(
        &mut q,
        &mut db,
        REMOVE,
        json!({"PortfolioId":PORT,"PrincipalARN":exact["PrincipalARN"]}),
    )?;
    q.principal = "other";
    assert_eq!(
        run(&mut q, &mut db, describe, key),
        Err(Error::ResourceNotFoundException)
    );
    Ok(())
}

#[test]
fn grants_are_authorized_and_bounded() -> Result<(), Error> {
    let mut db = Connection::open_in_memory()?;
    setup(&db)?;
    let local = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    let grant = |n, pattern| {
        if pattern {
            json!({"PrincipalARN":format!("arn:aws:iam:::role/demo{n}*"),"PrincipalType":"IAM_PATTERN","PortfolioId":PORT})
        } else {
            json!({"PrincipalARN":format!("arn:aws:iam::000000000000:user/demo{n}"),"PrincipalType":"IAM","PortfolioId":PORT})
        }
    };
    let mut denied = Request {
        allowed: &|_, _| false,
        random: &mut *q.random,
        ..q
    };
    assert_eq!(
        run(&mut denied, &mut db, ADD, grant(0, true)),
        Err(Error::AccessDeniedException)
    );
    let abandoned = db.transaction()?;
    q.run(&abandoned, ADD, &grant(0, true))?;
    drop(abandoned);
    assert_eq!(
        run(&mut q, &mut db, LIST, json!({"PortfolioId":PORT}))?,
        json!({"Principals":[]})
    );
    for i in 0..100 {
        run(&mut q, &mut db, ADD, grant(i, i < 10))?;
        if i == 9 {
            assert_eq!(
                run(&mut q, &mut db, ADD, grant(10, true)),
                Err(Error::LimitExceededException)
            );
        }
    }
    run(&mut q, &mut db, ADD, grant(0, true))?;
    assert_eq!(
        run(&mut q, &mut db, ADD, grant(100, false)),
        Err(Error::LimitExceededException)
    );
    assert_eq!(
        run(&mut q, &mut db, "DeletePortfolio", json!({"Id":PORT})),
        Err(Error::ResourceInUseException)
    );
    Ok(())
}

#[test]
fn interrupted_results_are_projected_without_rewriting_history() -> Result<(), Error> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    setup(&db)?;
    db.execute_batch("INSERT INTO aws_sc_provisioned VALUES(NULL,'us-east-1','pp-01','demo','practice','prod-01','pa-01','lpv3-01','UNDER_CHANGE','','','test','local','[]',1000,'rec-01','rec-01','');
    INSERT INTO aws_sc_records VALUES(NULL,'us-east-1','rec-01','PROVISION_PRODUCT','IN_PROGRESS','pp-01','demo','prod-01','pa-01','lpv3-01','[]','[]',1000,1200);")?;
    let local = Local {
        reads: Cell::new(0),
        valid: true,
    };
    let mut random = generator();
    let mut q = request(&mut random, &local);
    let key = json!({"Id":"rec-01"});
    let mut active = Request {
        busy: &|region, id| region == REGION && id == "pp-01",
        random: &mut *q.random,
        ..q
    };
    assert_eq!(
        run(&mut active, &mut db, "DescribeRecord", key.clone())?["RecordDetail"]["Status"],
        "IN_PROGRESS"
    );
    drop(db);
    let mut db = Connection::open(file.path())?;
    let result = run(&mut q, &mut db, "DescribeRecord", key)?;
    assert_eq!(result["RecordDetail"]["Status"], "FAILED");
    assert_eq!(
        result["RecordDetail"]["RecordErrors"][0]["Code"],
        "Interrupted"
    );
    assert_eq!(
        run(
            &mut q,
            &mut db,
            "DescribeProvisionedProduct",
            json!({"Name":"arn:aws:servicecatalog:us-east-1:000000000000:stack/demo/pp-01"})
        ),
        Err(Error::InvalidParametersException)
    );
    let product = run(
        &mut q,
        &mut db,
        "DescribeProvisionedProduct",
        json!({"Name":"demo"}),
    )?;
    assert_eq!(product["ProvisionedProductDetail"]["Status"], "ERROR");
    q.principal = "other";
    assert_eq!(
        run(&mut q, &mut db, "ScanProvisionedProducts", json!({}))?,
        json!({"ProvisionedProducts":[]})
    );
    let account = run(
        &mut q,
        &mut db,
        "ScanProvisionedProducts",
        json!({"AccessLevelFilter":{"Key":"Account","Value":"self"}}),
    )?;
    assert_eq!(
        account["ProvisionedProducts"][0],
        product["ProvisionedProductDetail"]
    );
    assert_eq!(
        db.query_row("SELECT status FROM aws_sc_records", [], |r| r
            .get::<_, String>(0))?,
        "IN_PROGRESS"
    );
    Ok(())
}

#[test]
fn catalog_metadata_errors_through_dispatch() {
    use tenka_sim_aws_catalog::{
        authorize::Policy, dispatch::Dispatcher, generate::Entropy, route::Index, table::Tables,
        value::Failure,
    };
    struct LocalCaller;
    impl Policy for LocalCaller {
        fn decide(&mut self, _: &str, _: &str, _: &str) -> Result<String, Failure> {
            Ok("allowed".into())
        }
    }
    impl Entropy for LocalCaller {
        fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
            bytes.fill(1);
            Ok(())
        }
    }
    let db = Connection::open_in_memory().unwrap();
    setup(&db).unwrap();
    // Only the metadata needed for the in-use and conflicting replay cases.
    db.execute_batch("INSERT INTO aws_sc_products(region,id,view_id,name,document,tags,created_ms)
        VALUES('us-east-1','prod-demo','view-demo','Demo','{}','{}',1);
        INSERT INTO aws_sc_portfolio_products(region,portfolio,product,path_id)
        SELECT region,arn,'prod-demo','path-demo' FROM aws_catalog_resources WHERE kind='portfolio';
        INSERT INTO aws_sc_tokens VALUES('us-east-1','CreateProduct','Demo','different','prod-demo','pa-demo');").unwrap();
    let service = tenka_sim_aws_catalog::load("servicecatalog")
        .unwrap()
        .with_service_checks()
        .attach(tenka_sim_catalog_management::hooks("servicecatalog"))
        .unwrap();
    let index = Index::new(vec![service]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &[REGION.into()],
        default_principal: "practice",
    };
    let missing = "ResourceNotFoundException";
    let invalid = "InvalidParametersException";
    let artifact = |parameters: Value| {
        json!({
            "ProductId":"prod-demo","IdempotencyToken":"local","Parameters":parameters
        })
    };
    let changes = db.total_changes();
    for (op, body, code, message) in [
        (
            "CreateProvisioningArtifact",
            artifact(json!({"Type":"MARKETPLACE_AMI","Info":{"Other":"demo"}})),
            invalid,
            "Only provisioning artifacts of Type CLOUD_FORMATION_TEMPLATE are supported.",
        ),
        (
            "CreateProvisioningArtifact",
            artifact(json!({"Info":{"ImportFromPhysicalId":"local"}})),
            invalid,
            "ImportFromPhysicalId is not supported; use LoadTemplateFromURL with a local S3 object.",
        ),
        (
            "CreateProvisioningArtifact",
            artifact(json!({"Info":{"Other":"demo"}})),
            invalid,
            "Info must hold exactly one key, LoadTemplateFromURL.",
        ),
        (
            "CreateProduct",
            json!({"Name":"Demo","Owner":"Team","ProductType":"CLOUD_FORMATION_TEMPLATE","IdempotencyToken":"local","ProvisioningArtifactParameters":{"Name":"two words","Info":{"Other":"demo"}}}),
            invalid,
            "Provisioning artifact names contain no spaces.",
        ),
        (
            "CreateProduct",
            json!({"Name":"Demo","Owner":"Team","ProductType":"MARKETPLACE","IdempotencyToken":"local","SourceConnection":{"ConnectionParameters":{}}}),
            invalid,
            "Only products of ProductType CLOUD_FORMATION_TEMPLATE are supported.",
        ),
        (
            "CreateProduct",
            json!({"Name":"Demo","Owner":"Team","ProductType":"MARKETPLACE","IdempotencyToken":"local","Description":"bad\u{7f}text"}),
            invalid,
            "Description contains a control character.",
        ),
        (
            "CreateProvisioningArtifact",
            artifact(json!({"Name":"bad\u{7f}text","Type":"MARKETPLACE_AMI"})),
            invalid,
            "Name contains a control character.",
        ),
        (
            "DeletePortfolio",
            json!({"Id":"port-absent","AcceptLanguage":"ja"}),
            invalid,
            "The simulator returns messages in English only (AcceptLanguage en).",
        ),
        (
            "DeletePortfolio",
            json!({"Id":"port-absent"}),
            missing,
            "The portfolio port-absent was not found.",
        ),
        (
            "DeletePortfolio",
            json!({"Id":PORT}),
            "ResourceInUseException",
            "The portfolio has associated products or principals; disassociate them first.",
        ),
        (
            "CreateProduct",
            json!({"Name":"Demo","Owner":"Team","ProductType":"CLOUD_FORMATION_TEMPLATE","IdempotencyToken":"local","ProvisioningArtifactParameters":{"Info":{"Other":"demo"}}}),
            invalid,
            "Info must hold exactly one key, LoadTemplateFromURL.",
        ),
        (
            "CreateProduct",
            product("Demo"),
            invalid,
            "The idempotency token was used with a different request.",
        ),
        (
            "DescribeProvisionedProduct",
            json!({"Name":"demo"}),
            missing,
            "The provisioned product was not found.",
        ),
        (
            "DescribeProvisionedProduct",
            json!({}),
            invalid,
            "Specify Id or Name.",
        ),
        (
            "DescribeProvisionedProduct",
            json!({"Id":"pp-01","Name":"demo"}),
            invalid,
            "Specify Id or Name, not both.",
        ),
        (
            "CreateProduct",
            json!({"Name":"Demo","Owner":"Team","ProductType":"CLOUD_FORMATION_TEMPLATE","IdempotencyToken":"local"}),
            invalid,
            "ProvisioningArtifactParameters is required for a CLOUD_FORMATION_TEMPLATE product.",
        ),
        (
            "CreateProduct",
            json!({"Name":"Demo","Owner":"Team","ProductType":"MARKETPLACE","IdempotencyToken":"local"}),
            invalid,
            "Only products of ProductType CLOUD_FORMATION_TEMPLATE are supported.",
        ),
    ] {
        let req = http::Request::post("/")
            .header("x-amz-target", format!("AWS242ServiceCatalogService.{op}"))
            .header("content-type", "application/x-amz-json-1.1")
            .body(body.to_string().into_bytes())
            .unwrap();
        let rep = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: time::OffsetDateTime::UNIX_EPOCH,
                entropy: &mut LocalCaller,
                policy: &mut LocalCaller,
                audit: &mut |_, _| {},
            },
        );
        let err: Value = serde_json::from_slice(rep.body()).unwrap();
        assert_eq!(rep.status(), 400, "{op}: {err}");
        assert_eq!(err["__type"], code, "{op}: {err}");
        assert_eq!(err["message"], message, "{op}: {err}");
        assert_eq!(db.total_changes(), changes, "{op} wrote to storage");
    }
}
