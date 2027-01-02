//! Regional application and wave definitions. Only application membership changes.
use crate::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::Transaction;
use std::collections::BTreeSet;

pub(crate) const HOOKS: &[Attachment] = &[
    ("mgn.CreateApplication.check", Hook::Check(tags)),
    ("mgn.CreateWave.check", Hook::Check(tags)),
    ("mgn.DeleteApplication.checkInUse", Hook::Stored(unused)),
    ("mgn.DeleteWave.checkInUse", Hook::Stored(unused)),
    ("mgn.AssociateApplications.handle", Hook::Handle(membership)),
    (
        "mgn.DisassociateApplications.handle",
        Hook::Handle(membership),
    ),
];

fn tags(input: &mut Fields) -> attach::Checked {
    if let Some(Raw::Object(tags)) = input.get("tags")
        && tags
            .keys()
            .any(|key| key.get(..4).is_some_and(|s| s.eq_ignore_ascii_case("aws:")))
    {
        return Err(Fault::invalid("Tag keys starting with aws: are reserved.").into());
    }
    Ok(())
}

fn conflict(message: String) -> Failure {
    attach::fault("conflict", "ConflictException", message)
}

// Only count references in the same Region. No server documents are returned.
fn members(tx: &Transaction, owner: &Row) -> Result<i64> {
    let (kind, path) = match owner.kind.as_str() {
        "application" => ("sourceServer", "$.applicationID"),
        "wave" => ("application", "$.waveID"),
        _ => return Err(internal().into()),
    };
    Ok(tx.query_row(
        "SELECT count(*) FROM aws_catalog_resources
         WHERE service='mgn' AND region=?1 AND kind=?2 AND json_extract(document,?3)=?4",
        (&owner.region, kind, path, &owner.id),
        |r| r.get(0),
    )?)
}

fn unused(_: &mut Lookup, tx: &Transaction, row: &mut Row) -> Result<()> {
    let count = members(tx, row)?;
    if count > 0 {
        let field = if row.kind == "wave" {
            "applicationIDs"
        } else {
            "sourceServerIDs"
        };
        return Err(conflict(format!(
            "The {} {} still has {count} associated {field}; disassociate them first.",
            row.kind, row.id
        ))
        .into());
    }
    Ok(())
}

fn saved(tx: &Transaction, region: &str, kind: &str, id: &str, arn: &str) -> Result<Row> {
    match read::find_arn(tx, "mgn", arn) {
        Ok(row) if row.kind == kind && row.region == region && row.id == id => Ok(row),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(attach::fault(
                "notfound",
                "ResourceNotFoundException",
                format!("The {kind} {id} does not exist."),
            )
            .into())
        }
        Err(err) => Err(err.into()),
    }
}

fn membership(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let add = q.call.name == "AssociateApplications";
    let wave = text(q.input, "waveID");
    let Some(Raw::Array(ids)) = q.input.get("applicationIDs") else {
        return Err(internal().into());
    };
    let mut seen = BTreeSet::new();
    let mut applications = Vec::with_capacity(ids.len());
    for value in ids {
        let Raw::String(id) = value else {
            return Err(internal().into());
        };
        if !seen.insert(id) {
            return Err(Failure::from(Fault::invalid(format!(
                "applicationIDs names {id} more than once."
            )))
            .into());
        }
        applications.push((id, attach::arn(q, "application", id)?));
    }
    // Check the owner and every member, in request order, before looking up any row.
    let target = attach::arn(q, "wave", wave)?;
    q.auth.authorize(&target)?;
    for (_, arn) in &applications {
        q.auth.authorize(arn)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let owner = saved(&tx, &q.call.region, "wave", wave, &target)?;
    if add && matches!(owner.document.get("isArchived"), Some(Raw::Bool(true))) {
        return Err(conflict(format!("The wave {wave} is archived.")).into());
    }
    let mut added = false;
    for (id, arn) in applications {
        let mut row = saved(&tx, &q.call.region, "application", id, &arn)?;
        let current = text(&row.document, "waveID");
        if add {
            if current == wave {
                continue;
            }
            if !current.is_empty() {
                return Err(conflict(format!(
                    "The application {id} belongs to wave {current}; disassociate it first."
                ))
                .into());
            }
            row.document
                .insert("waveID".into(), Raw::String(wave.into()));
            added = true;
        } else {
            if current.is_empty() {
                continue;
            }
            if current != wave {
                return Err(conflict(format!(
                    "The application {id} does not belong to wave {wave}."
                ))
                .into());
            }
            row.document.remove("waveID");
        }
        write::update_row(&tx, &row)?;
    }
    if added && members(&tx, &owner)? > 1000 {
        return Err(attach::fault(
            "limit",
            "ServiceQuotaExceededException",
            "The Max applications per wave quota of 1000 would be exceeded.",
        )
        .into());
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
