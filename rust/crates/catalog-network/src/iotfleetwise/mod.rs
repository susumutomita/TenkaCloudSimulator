//! AWS IoT FleetWise: signal catalogs with their nodes, vehicle models,
//! decoder manifests, vehicles, fleets and data collection campaigns. The
//! resources are catalog rows. The lists that a resource holds have tables of
//! their own, keyed by the ID of the row, so a resource that is deleted and
//! created again under the same name starts empty.
mod campaigns;
mod condition;
mod decoders;
mod delivery;
mod models;
mod nodes;
mod telemetry;
mod vehicles;

use rusqlite::{Connection, Transaction};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, fault, text},
    control::Control,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::{self, Row, page, read, write},
    value::{Canonical, Failure, stamp},
};

const MODEL: &str = "iotfleetwise";

pub(super) const CONTROL: Control = Control {
    path: "/_simulator/v1/iotfleetwise/telemetry",
    limit: 1 << 20,
    example: r#"{"region", "vehicleName", "samples": [{"signal", "timeMs", "value"}]}"#,
    serve: delivery::ingest,
};

macro_rules! sites {
    ($($hook:ident($function:expr): $($site:literal)+;)+) => {
        &[$($((concat!("iotfleetwise.", $site), Hook::$hook($function)),)+)+]
    };
}

pub(super) const HOOKS: &[Attachment] = sites! {
    Handle(generic):
        "CreateSignalCatalog.handle" "GetSignalCatalog.handle" "ListSignalCatalogs.handle"
        "DeleteSignalCatalog.handle" "GetFleet.handle" "ListFleets.handle" "UpdateFleet.handle"
        "DeleteFleet.handle" "GetModelManifest.handle" "ListModelManifests.handle"
        "DeleteModelManifest.handle" "GetDecoderManifest.handle" "ListDecoderManifests.handle"
        "DeleteDecoderManifest.handle" "GetVehicle.handle" "ListVehicles.handle"
        "DeleteVehicle.handle" "GetCampaign.handle" "ListCampaigns.handle" "DeleteCampaign.handle";
    Handle(create_in_catalog): "CreateFleet.handle" "CreateModelManifest.handle";
    Handle(nodes::update): "UpdateSignalCatalog.handle";
    Handle(nodes::list): "ListSignalCatalogNodes.handle";
    Handle(models::update): "UpdateModelManifest.handle";
    Handle(models::list): "ListModelManifestNodes.handle";
    Handle(decoders::create): "CreateDecoderManifest.handle";
    Handle(decoders::update): "UpdateDecoderManifest.handle";
    Handle(decoders::list):
        "ListDecoderManifestSignals.handle" "ListDecoderManifestNetworkInterfaces.handle";
    Handle(vehicles::create): "CreateVehicle.handle";
    Handle(vehicles::update): "UpdateVehicle.handle";
    Handle(vehicles::join): "AssociateVehicleFleet.handle" "DisassociateVehicleFleet.handle";
    Handle(vehicles::list): "ListVehiclesInFleet.handle" "ListFleetsForVehicle.handle";
    Handle(campaigns::create): "CreateCampaign.handle";
    Handle(campaigns::update): "UpdateCampaign.handle";
    Handle(campaigns::status): "GetVehicleStatus.handle";
    Check(nodes::check_create): "CreateSignalCatalog.check";
    Check(nodes::check_update): "UpdateSignalCatalog.check";
    Check(models::check): "CreateModelManifest.check" "UpdateModelManifest.check";
    Check(decoders::check): "CreateDecoderManifest.check" "UpdateDecoderManifest.check";
    Check(vehicles::check): "CreateVehicle.check";
    Check(vehicles::check_update): "UpdateVehicle.check";
    Check(campaigns::check): "CreateCampaign.check";
    Check(full_lists):
        "ListFleets.check" "ListModelManifests.check" "ListDecoderManifests.check"
        "ListVehicles.check" "ListCampaigns.check";
    Stored(nodes::store): "Resources.signalCatalog.checkCreate";
    Stored(models::store): "Resources.modelManifest.checkCreate";
    Stored(decoders::store): "Resources.decoderManifest.checkCreate";
    Stored(vehicles::store): "Resources.vehicle.checkCreate";
    Stored(campaigns::store): "Resources.campaign.checkCreate";
    Stored(vehicles::targeted): "DeleteFleet.checkDelete" "DeleteVehicle.checkDelete";
    Reference(same_region):
        "Resources.fleet.checkRef" "Resources.modelManifest.checkRef"
        "Resources.decoderManifest.checkRef" "Resources.vehicle.checkRef"
        "Resources.campaign.checkRef";
};

// The members that the official exceptions require.
fn about(kind: &str, code: &str, message: String, member: &str, id: &str, of: &str) -> Failure {
    Failure {
        fields: Fields::from([
            (member.into(), Raw::String(id.into())),
            ("resourceType".into(), Raw::String(of.into())),
        ]),
        ..fault(kind, code, message)
    }
}
fn absent(kind: &str, id: &str) -> Failure {
    let message = format!("The {kind} {id} does not exist.");
    about(
        "notfound",
        "ResourceNotFoundException",
        message,
        "resourceId",
        id,
        kind,
    )
}
fn conflict(message: String, id: &str, kind: &str) -> Failure {
    about(
        "conflict",
        "ConflictException",
        message,
        "resource",
        id,
        kind,
    )
}
fn limit(message: String, id: &str, kind: &str) -> Failure {
    about(
        "limit",
        "LimitExceededException",
        message,
        "resourceId",
        id,
        kind,
    )
}
fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}

/// Give a refusal of the shared executor the members of its exception.
fn complete(mut failure: Failure, id: &str, kind: &str) -> Failure {
    if !failure.fields.is_empty() {
        return failure;
    }
    let message = std::mem::take(&mut failure.fault.message);
    match (failure.fault.kind.as_str(), failure.code.as_deref()) {
        ("notfound", _) => about(
            "notfound",
            "ResourceNotFoundException",
            message,
            "resourceId",
            id,
            kind,
        ),
        ("limit", _) => limit(message, id, kind),
        ("conflict", _) => conflict(message, id, kind),
        ("dependents", Some(code @ "ConflictException")) => {
            about("dependents", code, message, "resource", id, kind)
        }
        _ => {
            failure.fault.message = message;
            failure
        }
    }
}

fn generic(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let kind = q.call.spec["Resource"].as_str().unwrap_or_default();
    let resource = attach::resource(q, kind)?;
    attach::generic(q, input, out).map_err(|error| {
        let mut id = q.identifier(resource);
        if id.is_empty() {
            id = text(q.input, resource["NameMember"].as_str().unwrap_or_default()).into();
        }
        complete(attach::refusal(error), &id, kind).into()
    })
}

/// Ask IAM about the resources that the request names, besides its own.
fn authorize_named(q: &mut Lookup<'_, '_, '_, '_>, members: &[&str]) -> Result<()> {
    for member in members {
        let arn = text(q.input, member);
        if !arn.is_empty() {
            q.auth.authorize(arn)?;
        }
    }
    Ok(())
}

fn create_in_catalog(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_named(q, &["signalCatalogArn"])?;
    generic(q, input, out)
}

/// The resources of each Region are separate.
fn same_region(row: &Row, target: &Row) -> Checked {
    if row.region == target.region {
        Ok(())
    } else {
        Err(absent(&target.kind, &target.arn))
    }
}

fn full_lists(input: &mut Fields) -> Checked {
    if input.contains_key("listResponseScope") {
        return Err(invalid(
            "listResponseScope is not supported by the simulator; lists return full summaries.",
        ));
    }
    for member in ["attributeNames", "attributeValues"] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} filters are not supported by the simulator."
            )));
        }
    }
    Ok(())
}

/// Units, values and condition expressions have no official pattern, so
/// control characters are refused here. The names of a map have one.
fn printable(input: &Fields) -> Checked {
    fn plain(value: &Raw) -> bool {
        match value {
            Raw::String(text) => !text.chars().any(|c| c < ' ' || c == '\u{7f}'),
            Raw::Array(items) => items.iter().all(plain),
            Raw::Object(fields) => fields.values().all(plain),
            _ => true,
        }
    }
    if input.values().all(plain) {
        Ok(())
    } else {
        Err(invalid(
            "Request strings must not contain control characters.",
        ))
    }
}

fn items<'a>(fields: &'a Fields, member: &str) -> &'a [Raw] {
    match fields.get(member) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}
fn member<'a>(value: &'a Raw, name: &str) -> &'a str {
    match value {
        Raw::Object(fields) => text(fields, name),
        _ => "",
    }
}
fn word(value: &Raw) -> &str {
    match value {
        Raw::String(text) => text,
        _ => "",
    }
}

fn arn(q: &Lookup<'_, '_, '_, '_>, path: &str, name: &str) -> String {
    format!(
        "arn:aws:iotfleetwise:{}:{}:{path}/{name}",
        q.call.region, q.env.account
    )
}

/// A resource of this Region by its name.
fn load(db: &Connection, region: &str, kind: &str, name: &str) -> Result<Row> {
    read::find_by(db, MODEL, region, kind, "", name, "name").map_err(|error| match error {
        store::Error::Database(rusqlite::Error::QueryReturnedNoRows) => absent(kind, name).into(),
        error => error.into(),
    })
}

/// A resource of this Region by its ARN.
fn by_arn(db: &Connection, region: &str, kind: &str, arn: &str) -> Result<Row> {
    match read::find_arn(db, MODEL, arn) {
        Ok(row) if row.kind == kind && row.region == region => Ok(row),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(absent(kind, arn).into())
        }
        Err(error) => Err(error.into()),
    }
}

fn corrupt(_: raw::Fault) -> store::Error {
    store::Error::Invalid("corrupt stored AWS IoT FleetWise item")
}

/// Authorize a resource by the ARN that its name forms, then change its row
/// and the time of its last modification in one transaction.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    (kind, path, name): (&str, &str, &str),
    apply: impl FnOnce(&Lookup<'_, '_, '_, '_>, &Transaction<'_>, &mut Row) -> Result<()>,
) -> Result<Row> {
    let target = arn(q, path, name);
    q.auth.authorize(&target)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut row = load(&tx, &q.call.region, kind, name)?;
    apply(q, &tx, &mut row)?;
    touch(q, &mut row);
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(row)
}

fn touch(q: &Lookup<'_, '_, '_, '_>, row: &mut Row) {
    let now = stamp::format(attach::clock(q));
    row.document
        .insert("lastModificationTime".into(), Raw::String(now));
}

fn named(q: &Lookup<'_, '_, '_, '_>, row: Row, member: &str) -> Result<Fields> {
    attach::output(
        q,
        Fields::from([
            (member.into(), Raw::String(row.name)),
            ("arn".into(), Raw::String(row.arn)),
        ]),
    )
}

/// Delete the lists of the resources that no longer exist.
fn purge(tx: &Transaction<'_>) -> Result<()> {
    for table in ["nodes", "model_nodes", "decoders", "interfaces"] {
        tx.execute(
            &format!(
                "DELETE FROM aws_fleetwise_{table} WHERE owner NOT IN
                 (SELECT id FROM aws_catalog_resources WHERE service='iotfleetwise')"
            ),
            [],
        )
        .map_err(store::Error::from)?;
    }
    Ok(())
}

/// One page of a complete list. The token is the position of the next item,
/// bound to the operation, the Region, the caller and the other members.
fn page(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Input,
    member: &str,
    items: Vec<Raw>,
) -> Result<Fields> {
    let scope = store::fingerprint(input, &["nextToken", "maxResults"]).map_err(Failure::from)?;
    let scope = format!("{}\0{scope}", q.call.principal);
    let start = match input.get("nextToken") {
        Some(Canonical::String(token)) => {
            page::page_after(token, q.call.name, &q.call.region, &scope)
                .and_then(|after| usize::try_from(after).ok())
                .filter(|after| *after <= items.len())
                .ok_or_else(|| invalid("The nextToken was not issued for this request."))?
        }
        _ => 0,
    };
    let size = match input.get("maxResults") {
        Some(Canonical::Integer(size)) => usize::try_from(*size).unwrap_or_default(),
        _ => 100,
    };
    let end = start.saturating_add(size).min(items.len());
    let more = end < items.len();
    let items = items.into_iter().take(end).skip(start).collect();
    let mut reply = Fields::from([(member.into(), Raw::Array(items))]);
    if more {
        let token = page::page_token(q.call.name, &q.call.region, &scope, end as i64);
        reply.insert("nextToken".into(), Raw::String(token));
    }
    attach::output(q, reply)
}
