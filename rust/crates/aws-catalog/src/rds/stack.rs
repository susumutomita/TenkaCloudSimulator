//! CloudFormation owns the placement of a stack's PostgreSQL instance.
//! The catalog validates and stores the declaration. Only the engine's
//! readiness report, never the passage of time, marks the instance available.
use super::{clock, events, input, topology};
use crate::{
    Route, Service, admit,
    dispatch::Fields,
    generate::{Entropy, Environment},
    prepare::Candidate,
    raw::{self, Raw},
    references,
    response::sprint,
    store::{self, Row, read, write},
    validate,
};
use anyhow::{Result, anyhow, bail, ensure};
use rusqlite::Transaction;
use serde_json::Value;
use std::sync::OnceLock;
use time::OffsetDateTime;
mod placement;
pub use placement::{Placement, without_stack_member};
#[cfg(all(test, any(feature = "service-rds", feature = "all-services")))]
mod tests;

pub const SUBNET_GROUP: &str = "dbSubnetGroup";
pub const INSTANCE: &str = "dbInstance";
const MEMBER: &str = "SimulatorStack";

pub struct Prepared {
    operation: &'static str,
    resource: &'static Value,
    row: Row,
}

fn binding() -> Result<&'static Service> {
    static SERVICE: OnceLock<Result<Service, String>> = OnceLock::new();
    SERVICE
        .get_or_init(|| crate::load("rds").map_err(|e| e.to_string()))
        .as_ref()
        .map_err(|e| anyhow!("{e}"))
}
fn error(e: references::Error) -> anyhow::Error {
    match e {
        references::Error::Store(e) => e.into(),
        references::Error::Modeled(e) => e.fault.into(),
    }
}

// Both declarations use their validated name as their identity.
struct Named;
impl Entropy for Named {
    fn fill(&mut self, _: &mut [u8]) -> Result<()> {
        bail!("unexpected generated identity in an RDS stack declaration")
    }
}

pub fn prepare(
    region: &str,
    account: &str,
    operation: &str,
    input: &Value,
    now: OffsetDateTime,
) -> Result<Prepared> {
    let (operation, kind) = match operation {
        "CreateDBSubnetGroup" => ("CreateDBSubnetGroup", SUBNET_GROUP),
        "CreateDBInstance" => ("CreateDBInstance", INSTANCE),
        _ => bail!("unsupported RDS stack operation {operation}"),
    };
    let service = binding()?;
    let Route::Declared { spec, .. } = service.route(operation) else {
        bail!("missing RDS declaration for {operation}")
    };
    let resource = service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == kind)
        .ok_or_else(|| anyhow!("missing RDS resource {kind}"))?;
    let raw = Raw::Object(raw::json_object(&serde_json::to_vec(input)?)?);
    let canonical = validate::input(service, operation, &raw).map_err(|e| e.fault)?;
    let mut fields = Fields::new();
    for (key, value) in canonical {
        fields.insert(key, value.stored()?);
    }
    input::check(operation, &mut fields).map_err(|e| e.fault)?;
    let candidate = Candidate {
        service,
        name: operation,
        region,
        spec,
        input: &fields,
    };
    let row = candidate
        .build(
            &mut Environment {
                region,
                account,
                principal: "",
                now: clock(now),
                entropy: &mut Named,
            },
            resource,
            None,
            0,
        )
        .map_err(error)?;
    Ok(Prepared {
        operation,
        resource,
        row,
    })
}

impl Prepared {
    pub fn arn(&self) -> &str {
        &self.row.arn
    }
    pub fn name(&self) -> &str {
        &self.row.name
    }
    pub fn authorize<E>(
        &self,
        mut authorize: impl FnMut(&str, &str) -> Result<(), E>,
    ) -> Result<(), E> {
        authorize(&format!("rds:{}", self.operation), self.arn())?;
        if !self.row.tags.is_empty() {
            authorize("rds:AddTagsToResource", self.arn())?;
        }
        Ok(())
    }
    /// The caller commits only when all resources in the stack succeed.
    pub fn create(&self, tx: &Transaction<'_>, zone: &str, placement: &Placement) -> Result<()> {
        let mut row = self.row.clone();
        row.document.insert(MEMBER.into(), placement.raw()?);
        if !zone.is_empty() {
            row.document
                .insert("AvailabilityZone".into(), Raw::String(zone.into()));
        }
        admit::admit(tx, self.resource, &mut row, None).map_err(error)?;
        let (document, tags) = write::encode_row(&row)?;
        let ordered = placement.initial(&document)?;
        write::insert_encoded(tx, &row, &ordered, &tags)?;
        write::within_budget(tx)?;
        Ok(())
    }
}

fn find(tx: &Transaction<'_>, region: &str, kind: &str, name: &str) -> Result<Option<Row>> {
    ensure!(
        matches!(kind, INSTANCE | SUBNET_GROUP),
        "unsupported RDS stack kind {kind}"
    );
    match read::find(tx, "rds", region, kind, "", name) {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(e) => Err(e.into()),
    }
}
fn missing() -> anyhow::Error {
    anyhow::Error::new(rusqlite::Error::QueryReturnedNoRows).context("sql: no rows in result set")
}
pub fn subnets(tx: &Transaction<'_>, region: &str, name: &str) -> Result<Vec<String>> {
    let group = find(tx, region, SUBNET_GROUP, name)?.ok_or_else(missing)?;
    topology::ids(
        group.document.get("Subnets"),
        "SubnetIdentifier",
        "subnet-",
        2..=20,
    )
    .ok_or_else(|| anyhow!("the stored DB subnet group {name} cannot be read"))
}
fn owned(
    tx: &Transaction<'_>,
    region: &str,
    kind: &str,
    name: &str,
    stack_id: &str,
) -> Result<Option<(Row, Placement)>> {
    let Some(row) = find(tx, region, kind, name)? else {
        return Ok(None);
    };
    let placement = Placement::read(row.document.get(MEMBER))?;
    Ok((placement.stack_id == stack_id).then_some((row, placement)))
}
fn instance(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
    stack_id: &str,
) -> Result<(Row, Placement)> {
    owned(tx, region, INSTANCE, name, stack_id)?.ok_or_else(missing)
}
pub fn instance_placement(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
    stack_id: &str,
) -> Result<(Placement, bool)> {
    let (row, place) = instance(tx, region, name, stack_id)?;
    Ok((
        place,
        matches!(row.document.get("DBInstanceStatus"),Some(Raw::String(s)) if s=="available"),
    ))
}
pub fn available(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
    stack_id: &str,
    version: &str,
    now: OffsetDateTime,
) -> Result<()> {
    let (mut row, place) = instance(tx, region, name, stack_id)?;
    let status = row.document.get("DBInstanceStatus").unwrap_or(&Raw::Null);
    if !matches!(status,Raw::String(s) if s=="creating")
        || !version.strip_prefix("15.").is_some_and(|minor| {
            (1..=3).contains(&minor.len()) && minor.bytes().all(|b| b.is_ascii_digit())
        })
    {
        bail!(
            "the report of the engine of DB instance {name} does not fit: it is {}",
            sprint(status)
        );
    }
    row.document
        .insert("DBInstanceStatus".into(), Raw::String("available".into()));
    row.document
        .insert("EngineVersion".into(), Raw::String(version.into()));
    row.document.insert(
        "Endpoint".into(),
        Raw::Object(Fields::from([
            ("Address".into(), Raw::String(place.endpoint)),
            ("Port".into(), Raw::Number(place.port.to_string())),
        ])),
    );
    write::update_row(tx, &row)?;
    events::instance_created(tx, &row, clock(now)).map_err(error)
}
pub fn delete(
    tx: &Transaction<'_>,
    region: &str,
    kind: &str,
    name: &str,
    stack_id: &str,
    now: OffsetDateTime,
) -> Result<()> {
    let Some((row, _)) = owned(tx, region, kind, name, stack_id)? else {
        return if kind == SUBNET_GROUP {
            Ok(())
        } else {
            Err(missing())
        };
    };
    write::delete_row(tx, &row)?;
    if kind == INSTANCE {
        events::record(tx, &row, "DeleteDBInstance", clock(now)).map_err(error)?;
    }
    Ok(())
}
pub fn count(
    tx: &Transaction<'_>,
    region: &str,
    kind: &str,
    name: &str,
    stack_id: &str,
) -> Result<i64> {
    Ok(i64::from(
        owned(tx, region, kind, name, stack_id)?.is_some(),
    ))
}
