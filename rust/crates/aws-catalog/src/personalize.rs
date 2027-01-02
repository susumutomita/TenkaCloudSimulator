//! Manual solution configuration. ACTIVE describes the configuration only.
//! No solution version, training result or recommendation is created here.
pub use crate::checks::personalize::member;
use crate::{
    Service, admit,
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    generate::Environment,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, read},
    value::{Failure, stamp},
};
use rusqlite::{Connection, Transaction};
use std::collections::BTreeMap;

pub(crate) const HOOKS: &[Attachment] = &[
    ("personalize.CreateSolution.handle", Hook::Handle(create)),
    ("personalize.DeleteSolution.handle", Hook::Handle(delete)),
];

fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = attach::arn(q, "solution", text(q.input, "name"))?;
    q.auth.authorize(text(q.input, "datasetGroupArn"))?;
    q.auth.authorize(&arn)?;
    let tags = tags(q, &arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let solution = insert_solution(&tx, q.call.service, q.env, q.input, tags)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out.output(&solution)?)
}

/// The tags of a request for a new resource, which need a permission of their
/// own.
pub fn tags(q: &mut Lookup<'_, '_, '_, '_>, arn: &str) -> Result<BTreeMap<String, String>> {
    let tags = attach::requested_tags(q, "tags");
    if tags.len() > store::write::MAX_TAGS_PER_RESOURCE {
        return Err(Failure::from(Fault {
            kind: "tags".into(),
            message: format!(
                "At most {} tags are supported per resource.",
                store::write::MAX_TAGS_PER_RESOURCE
            ),
        })
        .into());
    }
    if !tags.is_empty() {
        q.auth.action("personalize:TagResource", arn)?;
    }
    Ok(tags)
}

fn delete(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let arn = text(q.input, "solutionArn");
    q.auth.authorize(arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    delete_solution(&tx, &q.call.region, arn)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

/// The only recipe that the simulator trains.
pub const RECIPE: &str = "arn:aws:personalize:::recipe/aws-popularity-count";
const GROUP_LIMIT: usize = 10;

fn text<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

pub(crate) fn check_solution(input: &Fields) -> std::result::Result<(), Fault> {
    let enabled = |key: &str| input.get(key) == Some(&Raw::Bool(true));
    if enabled("performAutoML") {
        return Err(Fault::invalid(format!(
            "performAutoML is not supported by the simulator; set recipeArn to {RECIPE}."
        )));
    }
    let recipe = text(input, "recipeArn");
    if recipe != RECIPE {
        return Err(Fault::invalid(format!(
            "The simulator trains only the Popularity-Count recipe ({RECIPE}); recipe {} is not supported.",
            crate::handover::quote(recipe)
        )));
    }
    if enabled("performHPO") {
        return Err(Fault::invalid(
            "performHPO is not supported: Popularity-Count has no exposed hyperparameters.",
        ));
    }
    if input.get("performAutoTraining") != Some(&Raw::Bool(false)) {
        return Err(Fault::invalid(
            "Automatic training is not supported by the simulator; set performAutoTraining to false and call CreateSolutionVersion.",
        ));
    }
    if enabled("performIncrementalUpdate") {
        return Err(Fault::invalid(
            "performIncrementalUpdate is supported only for the semantic-similarity recipe.",
        ));
    }
    if matches!(input.get("solutionConfig"), Some(Raw::Object(config)) if !config.is_empty()) {
        return Err(Fault::invalid(
            "solutionConfig is not supported by the simulator: Popularity-Count is trained without configuration.",
        ));
    }
    if text(input, "eventType").chars().any(char::is_control) {
        return Err(Fault::invalid(
            "eventType must not contain control characters.",
        ));
    }
    Ok(())
}

/// The caller supplies shape-checked fields and validated tags after authorizing
/// the group, solution and tagging operation. Roll back the transaction on error.
pub fn insert_solution(
    tx: &Transaction<'_>,
    service: &Service,
    env: &Environment<'_>,
    input: &Fields,
    tags: BTreeMap<String, String>,
) -> Result<Row> {
    check_solution(input).map_err(|fault| Failure {
        fault,
        code: Some("InvalidInputException".into()),
        fields: Fields::new(),
    })?;
    let def = service.definition();
    let resource = def
        .resources
        .iter()
        .find(|r| def.model == "personalize" && r["Kind"] == "solution")
        .ok_or(store::Error::Invalid(
            "missing Personalize solution definition",
        ))?;
    let group = text(input, "datasetGroupArn");
    require_row(tx, env.region, "datasetGroup", group)?;
    let count = read::list(tx, "personalize", env.region, "solution", "")?
        .iter()
        .filter(|r| text(&r.document, "datasetGroupArn") == group)
        .count();
    if count >= GROUP_LIMIT {
        return Err(Failure {
            fault: Fault {
                kind: "limit".into(),
                message: format!("A dataset group holds at most {GROUP_LIMIT} active solutions."),
            },
            code: Some("LimitExceededException".into()),
            fields: Fields::new(),
        }
        .into());
    }
    let name = text(input, "name");
    let mut row = Row {
        service: def.model.clone(),
        region: env.region.into(),
        kind: "solution".into(),
        id: name.into(),
        name: name.into(),
        tags,
        ..Row::default()
    };
    let pattern = resource["ARN"]
        .as_str()
        .ok_or(store::Error::Invalid("missing solution ARN pattern"))?;
    row.arn = env.arn(pattern, &row, None, input);
    let now = stamp::format(env.now);
    for (key, value) in [
        ("name", name),
        ("solutionArn", &row.arn),
        ("datasetGroupArn", group),
        ("recipeArn", RECIPE),
        ("status", "ACTIVE"),
        ("creationDateTime", &now),
        ("lastUpdatedDateTime", &now),
    ] {
        row.document.insert(key.into(), Raw::String(value.into()));
    }
    for key in ["performHPO", "performAutoML", "performAutoTraining"] {
        row.document.insert(key.into(), Raw::Bool(false));
    }
    if input.contains_key("performIncrementalUpdate") {
        row.document
            .insert("performIncrementalUpdate".into(), Raw::Bool(false));
    }
    if !text(input, "eventType").is_empty() {
        row.document
            .insert("eventType".into(), input["eventType"].clone());
    }
    if let Some(config) = input.get("solutionConfig") {
        row.document.insert("solutionConfig".into(), config.clone());
    }
    admit::insert(tx, resource, &mut row, None)?;
    Ok(row)
}

/// Call after authorizing the solution ARN. Roll back the whole transaction on error.
pub fn delete_solution(tx: &Transaction<'_>, region: &str, arn: &str) -> Result<()> {
    let solution = require_row(tx, region, "solution", arn)?;
    let linked = |row: &Row| text(&row.document, "solutionArn") == arn;
    if let Some(campaign) = read::list(tx, "personalize", region, "campaign", "")?
        .into_iter()
        .find(linked)
    {
        return Err(Failure {
            fault: Fault {
                kind: "dependents".into(),
                message: format!(
                    "The campaign {} uses a version of the solution; delete it first.",
                    campaign.arn
                ),
            },
            code: Some("ResourceInUseException".into()),
            fields: Fields::new(),
        }
        .into());
    }
    for version in read::list(tx, "personalize", region, "solutionVersion", "")?
        .into_iter()
        .filter(linked)
    {
        store::write::delete_row(tx, &version)?;
    }
    store::write::delete_row(tx, &solution)?;
    Ok(())
}

/// A resource of this service in the Region, by its ARN.
pub fn require_row(tx: &Connection, region: &str, kind: &str, arn: &str) -> Result<Row> {
    match read::find_arn(tx, "personalize", arn) {
        Ok(r) if r.kind == kind && r.region == region => Ok(r),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(Failure::from(Fault {
                kind: "notfound".into(),
                message: format!("The {kind} {arn} does not exist."),
            })
            .into())
        }
        Err(e) => Err(e.into()),
    }
}

#[cfg(all(test, any(feature = "all-services", feature = "service-personalize")))]
mod tests {
    use super::*;
    use crate::{generate::Entropy, references::Error, store::testing::db};
    use time::OffsetDateTime;

    struct NoRandom;
    impl Entropy for NoRandom {
        fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
            panic!("manual configuration needs no random input")
        }
    }
    const GROUP: &str = "arn:aws:personalize:us-east-1:000000000000:dataset-group/demo";

    fn manual() -> Fields {
        Fields::from([
            ("name".into(), Raw::String("manual".into())),
            ("datasetGroupArn".into(), Raw::String(GROUP.into())),
            ("recipeArn".into(), Raw::String(RECIPE.into())),
            ("performAutoTraining".into(), Raw::Bool(false)),
            ("eventType".into(), Raw::String("demo".into())),
            ("solutionConfig".into(), Raw::Object(Fields::new())),
        ])
    }

    #[test]
    fn configuration_is_scoped_and_never_creates_versions() {
        let mut db = db();
        let service = crate::load("personalize").unwrap();
        let env = Environment {
            region: "us-east-1",
            account: "000000000000",
            principal: "fixture",
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut NoRandom,
        };
        let insert = |tx: &Transaction<'_>, input: &Fields| {
            insert_solution(tx, &service, &env, input, BTreeMap::new())
        };
        let mut input = manual();
        let tx = db.transaction().unwrap();
        assert!(matches!(insert(&tx,&input),Err(Error::Modeled(f)) if f.fault.kind=="notfound"));
        tx.rollback().unwrap();
        let tx = db.transaction().unwrap();
        let mut group = Row {
            service: "personalize".into(),
            region: env.region.into(),
            kind: "datasetGroup".into(),
            arn: GROUP.into(),
            name: "demo".into(),
            id: "demo".into(),
            ..Row::default()
        };
        let res = service
            .definition()
            .resources
            .iter()
            .find(|r| r["Kind"] == "datasetGroup")
            .unwrap();
        admit::insert(&tx, res, &mut group, None).unwrap();
        let row = insert(&tx, &input).unwrap();
        assert_eq!(text(&row.document, "status"), "ACTIVE");
        assert_eq!(
            row.arn,
            "arn:aws:personalize:us-east-1:000000000000:solution/manual"
        );
        assert_eq!(row.document["solutionConfig"], input["solutionConfig"]);
        assert!(!row.document.contains_key("performIncrementalUpdate"));
        tx.commit().unwrap();

        let tx = db.transaction().unwrap();
        assert!(insert(&tx, &input).is_err());
        tx.rollback().unwrap();
        for i in 1..=10 {
            let tx = db.transaction().unwrap();
            input.insert("name".into(), Raw::String(format!("manual{i}")));
            if i == 10 {
                assert!(
                    matches!(insert(&tx,&input),Err(Error::Modeled(f)) if f.code.as_deref()==Some("LimitExceededException"))
                );
                tx.rollback().unwrap();
            } else {
                insert(&tx, &input).unwrap();
                tx.commit().unwrap();
            }
        }
        assert_eq!(
            read::list(&db, "personalize", env.region, "solution", "")
                .unwrap()
                .len(),
            10
        );
        assert!(
            read::list_region(&db, "personalize", env.region, "solutionVersion")
                .unwrap()
                .is_empty()
        );
        check_delete(&mut db, env.region, &row.arn);
    }

    fn check_delete(db: &mut rusqlite::Connection, region: &str, arn: &str) {
        let tx = db.transaction().unwrap();

        for (region, target) in [("us-west-2", arn), (region, GROUP)] {
            assert!(matches!(
                delete_solution(&tx, region, target),
                Err(Error::Modeled(f)) if f.fault.kind == "notfound"
            ));
        }
        for (kind, id, target) in [
            ("solutionVersion", "one", arn),
            ("solutionVersion", "two", arn),
            (
                "solutionVersion",
                "other",
                "arn:aws:personalize:us-east-1:000000000000:solution/manual1",
            ),
            ("campaign", "demo", arn),
        ] {
            let item = Row {
                service: "personalize".into(),
                region: region.into(),
                kind: kind.into(),
                id: id.into(),
                name: id.into(),
                arn: format!("arn:aws:personalize:us-east-1:000000000000:{kind}/{id}"),
                document: Fields::from([("solutionArn".into(), Raw::String(target.into()))]),
                seq: store::write::next_seq(&tx).unwrap(),
                ..Row::default()
            };
            store::write::insert_row(&tx, &item).unwrap();
        }
        tx.commit().unwrap();
        let tx = db.transaction().unwrap();
        let versions = |tx: &Transaction<'_>| {
            read::list(tx, "personalize", region, "solutionVersion", "").unwrap()
        };
        assert!(matches!(
            delete_solution(&tx, region, arn),
            Err(Error::Modeled(f)) if f.code.as_deref() == Some("ResourceInUseException")
        ));
        assert_eq!(versions(&tx).len(), 3);
        let campaign = read::list(&tx, "personalize", region, "campaign", "").unwrap();
        store::write::delete_row(&tx, &campaign[0]).unwrap();
        delete_solution(&tx, region, arn).unwrap();
        let remaining = versions(&tx);
        assert_eq!(remaining.len(), 1);
        assert_eq!(remaining[0].id, "other");
        tx.rollback().unwrap();
        let tx = db.transaction().unwrap();
        assert_eq!(versions(&tx).len(), 3);
        require_row(&tx, region, "solution", arn).unwrap();
        tx.rollback().unwrap();
    }

    #[test]
    fn manual_settings_require_explicit_opt_out() {
        let mut input = manual();
        input.remove("performAutoTraining");
        assert!(check_solution(&input).is_err());
        for key in [
            "performAutoML",
            "performHPO",
            "performAutoTraining",
            "performIncrementalUpdate",
        ] {
            let mut fields = manual();
            fields.insert(key.into(), Raw::Bool(true));
            assert!(check_solution(&fields).is_err());
        }
        for (key, value) in [
            ("eventType", Raw::String("demo\n".into())),
            (
                "solutionConfig",
                Raw::Object(Fields::from([("x".into(), Raw::Bool(false))])),
            ),
            ("recipeArn", Raw::String("unsupported".into())),
        ] {
            let mut fields = manual();
            fields.insert(key.into(), value);
            assert!(check_solution(&fields).is_err());
        }
    }
}
