//! Global metadata for the standalone account. The account profile belongs
//! to the team database, while alternate contacts are typed catalog rows.
use crate::{
    Service, admit,
    dispatch::Fields,
    lookup::Lookup,
    members::text,
    mutation, prepare,
    raw::{self, Fault, Raw},
    references::Result,
    store::{self, read, write},
    value::{self, Canonical, Failure},
};
use serde_json::Value;

pub(super) fn handles(service: &Service, spec: &Value) -> bool {
    let d = service.definition();
    if d.model != "account" || !d.global || !spec.as_object().is_some_and(|o| o.len() == 5) {
        return false;
    }
    let name = text(spec, "Name");
    if text(spec, "Check") != format!("account.{name}.check") {
        return false;
    }
    match (name, text(spec, "Kind"), text(spec, "Resource")) {
        ("GetAccountInformation" | "GetContactInformation", "read", "account")
        | ("PutAccountName" | "PutContactInformation", "put", "account") => {
            text(spec, "Handle") == format!("account.{name}.handle")
        }
        ("GetAlternateContact", "read", "alternateContact")
        | ("PutAlternateContact", "put", "alternateContact")
        | ("DeleteAlternateContact", "delete", "alternateContact") => {
            spec["Lookup"] == "AlternateContactType"
        }
        _ => false,
    }
}

pub(super) fn standalone(input: &Fields) -> std::result::Result<(), Failure> {
    if input.contains_key("AccountId") {
        return Err(Fault::invalid(
            "The simulator account is standalone; omit AccountId to address the calling account.",
        )
        .into());
    }
    Ok(())
}

pub(super) fn profile(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let id = q.env.account;
    q.auth
        .authorize(&format!("arn:aws:account::{id}:account"))?;
    match q.call.name {
        "GetAccountInformation" => {
            let (name, created): (String, Option<i64>) =
                q.db.query_row(
                    "SELECT name,created_ms FROM aws_account_profile WHERE account_id=?",
                    [id],
                    |r| Ok((r.get(0)?, r.get(1)?)),
                )
                .map_err(store::Error::Database)?;
            let mut out = Fields::from([
                ("AccountId".into(), Raw::String(id.into())),
                ("AccountName".into(), Raw::String(name)),
            ]);
            // Upgraded databases have no historical creation timestamp.
            if let Some(ms) = created {
                let date =
                    time::OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
                        .map_err(|_| store::Error::Invalid("invalid account creation date"))?;
                out.insert(
                    "AccountCreatedDate".into(),
                    Canonical::Timestamp(date).stored().map_err(Failure::from)?,
                );
            }
            Ok(out)
        }
        "GetContactInformation" => {
            let contact: Option<String> =
                q.db.query_row(
                    "SELECT contact FROM aws_account_profile WHERE account_id=?",
                    [id],
                    |r| r.get(0),
                )
                .map_err(store::Error::Database)?;
            let Some(json) = contact else {
                return Err(Failure {
                    fields: Default::default(),
                    fault: Fault {
                        kind: "notfound".into(),
                        message: "The standalone account has no saved primary contact.".into(),
                    },
                    code: Some("ResourceNotFoundException".into()),
                }
                .into());
            };
            let invalid = || store::Error::Invalid("invalid stored account contact");
            let contact = Raw::Object(raw::json_object(json.as_bytes()).map_err(|_| invalid())?);
            value::decode(
                q.call.service.model(),
                "ContactInformation",
                &contact,
                "ContactInformation",
                &Default::default(),
            )
            .map_err(|_| invalid())?;
            Ok(Fields::from([("ContactInformation".into(), contact)]))
        }
        "PutAccountName" => {
            let Some(Raw::String(name)) = q.input.get("AccountName") else {
                return Err(store::Error::Invalid("missing account name").into());
            };
            update(
                q,
                "UPDATE aws_account_profile SET name=? WHERE account_id=?",
                name,
            )
        }
        "PutContactInformation" => {
            // Replace the object, so omitted optional fields do not survive an update.
            let contact = q
                .input
                .get("ContactInformation")
                .ok_or(store::Error::Invalid("missing primary contact"))?;
            let json = String::from_utf8(raw::encode(contact).map_err(Failure::from)?)
                .map_err(|_| store::Error::Invalid("invalid account contact"))?;
            update(
                q,
                "UPDATE aws_account_profile SET contact=? WHERE account_id=?",
                &json,
            )
        }
        _ => Err(store::Error::Invalid("unknown account profile operation").into()),
    }
}

fn update(q: &Lookup<'_, '_, '_, '_>, statement: &str, value: &str) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    if tx
        .execute(statement, [value, q.env.account])
        .map_err(store::Error::Database)?
        != 1
    {
        return Err(store::Error::Invalid("standalone account profile is missing").into());
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

pub(super) fn put_alternate(q: &mut Lookup<'_, '_, '_, '_>, res: &Value) -> Result<Fields> {
    let (mut candidate, _) = prepare::create(q, res, 0)?;
    q.auth.target(&candidate.arn, None, None)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    match read::find_by(
        &tx,
        "account",
        &candidate.region,
        &candidate.kind,
        "",
        &candidate.id,
        "id",
    ) {
        Ok(mut row) => {
            if row.arn != candidate.arn {
                return Err(store::Error::Invalid("alternate contact identity mismatch").into());
            }
            row.document.extend(candidate.document);
            write::update_row(&tx, &row)?;
        }
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            admit::insert(&tx, res, &mut candidate, None)?
        }
        Err(e) => return Err(e.into()),
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-account")))]
#[test]
fn standalone_operations_are_registered_together() {
    let service = crate::load("account").unwrap();
    for name in [
        "GetAccountInformation",
        "PutAccountName",
        "GetContactInformation",
        "PutContactInformation",
        "PutAlternateContact",
        "GetAlternateContact",
        "DeleteAlternateContact",
    ] {
        assert!(super::supported(&service, name), "{name}");
    }
}
