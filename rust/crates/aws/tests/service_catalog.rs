#[path = "../src/service_catalog.rs"]
mod sc;
use rusqlite::{Connection, Transaction};
use sc::{Error, LocalTemplates, Request};
use serde_json::{Value, json};
use std::cell::Cell;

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
    q.run(db, op, &input, || false)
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
    assert_eq!(
        q.run(&mut db, "CreateProduct", &product("Demo"), || true),
        Err(Error::Cancelled)
    );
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
