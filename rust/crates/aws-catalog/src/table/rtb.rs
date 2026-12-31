//! RTB Fabric control plane. The two gateways own distinct views of one link.
//! Create, answer and delete update both views in the caller's transaction.
use super::{
    Connection, Failure, Fault, Fields, Lookup, OffsetDateTime, Result, Row, Service, Value, store,
    text, write,
};
use crate::{raw::Raw, store::read};
use rusqlite::Transaction;
use time::{Duration, format_description::well_known::Rfc3339};

const MODEL: &str = "rtbfabric";
const REQUESTER: &str = "requesterGateway";
const RESPONDER: &str = "responderGateway";

pub(crate) fn handles(service: &Service, spec: &Value) -> bool {
    if service.definition().model != MODEL {
        return false;
    }
    let name = text(spec, "Name");
    let fields: &[&str] = match (name, text(spec, "Kind"), text(spec, "Resource")) {
        ("GetRequesterGateway", "read", REQUESTER) | ("GetResponderGateway", "read", RESPONDER) => {
            &["Handle"]
        }
        ("CreateLink", "create", "link") => &["AuthorizeResource", "Check", "Record"],
        ("ListLinks", "list", "link") => &["AuthorizeResource"],
        ("AcceptLink", "update", "link") => &["Check", "CheckUpdate", "Record"],
        ("RejectLink", "update", "link") => &["CheckUpdate", "Record"],
        ("DeleteLink", "delete", "link") => &["Record"],
        _ => return false,
    };
    fields.iter().all(|key| {
        let site = match *key {
            "Handle" => "handle",
            "AuthorizeResource" => "authorizeResource",
            "Check" => "check",
            "CheckUpdate" => "checkUpdate",
            "Record" => "record",
            _ => return false,
        };
        spec[*key] == format!("{MODEL}.{name}.{site}")
    }) && spec.as_object().is_some_and(|m| {
        m.iter()
            .all(|(k, v)| !service.is_callback(v) || fields.contains(&k.as_str()))
    })
}

pub(crate) fn link_clock(model: &str, res: &Value) -> bool {
    model == MODEL && res["Kind"] == "link" && res["At"] == "rtbfabric.Resources.link.at"
}

pub(crate) fn at(row: &mut Row, now: OffsetDateTime) {
    if matches!(row.document.get("status"), Some(Raw::String(s)) if s == "REQUESTED")
        && let Some(Raw::String(created)) = row.document.get("createdAt")
        && let Ok(start) = OffsetDateTime::parse(created, &Rfc3339)
        && now - start >= Duration::days(7)
    {
        row.document
            .insert("status".into(), Raw::String("FAILED".into()));
    }
}

pub(super) fn no_masking(input: &Fields) -> std::result::Result<(), Failure> {
    if let Some(Raw::Object(attrs)) = input.get("attributes")
        && !matches!(attrs.get("responderErrorMasking"), None | Some(Raw::Null))
    {
        return Err(Fault {
            kind: "unsupported".into(),
            message: "Member attributes.responderErrorMasking is not supported by the simulator: responses are passed through unchanged.".into(),
        }.into());
    }
    Ok(())
}

fn field<'a>(r: &'a Row, key: &str) -> Result<&'a str> {
    match r.document.get(key) {
        Some(Raw::String(s)) => Ok(s),
        _ => Err(store::Error::Invalid("missing RTB link member").into()),
    }
}

pub(super) fn request(
    tx: &Transaction<'_>,
    q: &Lookup<'_, '_, '_, '_>,
    res: &Value,
    row: &Row,
) -> Result<()> {
    match read::find_by(tx, MODEL, &row.region, REQUESTER, "", &row.parent, "id") {
        Ok(_) => (),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(Failure::from(Fault::invalid(format!(
                "Only requester gateways can initiate links; {} is a responder gateway.",
                row.parent
            )))
            .into());
        }
        Err(e) => return Err(e.into()),
    }
    let id = field(row, "peerGatewayId")?;
    let peer = match read::find_by(tx, MODEL, &row.region, RESPONDER, "", id, "id") {
        Ok(p) => p,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(Failure::from(Fault {
                kind: "notfound".into(),
                message: format!("The responderGateway {id} does not exist."),
            })
            .into());
        }
        Err(e) => return Err(e.into()),
    };
    let mut other = Row {
        parent: peer.id.clone(),
        arn: q.env.arn(text(res, "ARN"), row, Some(&peer), q.input),
        tags: Default::default(),
        document: Fields::from([
            ("linkId".into(), Raw::String(row.id.clone())),
            ("gatewayId".into(), Raw::String(peer.id)),
            ("peerGatewayId".into(), Raw::String(row.parent.clone())),
            ("direction".into(), Raw::String("RESPONSE".into())),
        ]),
        seq: write::next_seq(tx)?,
        ..row.clone()
    };
    for key in ["status", "createdAt", "updatedAt"] {
        other
            .document
            .insert(key.into(), Raw::String(field(row, key)?.into()));
    }
    write::insert_row(tx, &other)?;
    Ok(())
}

fn peer(tx: &Transaction<'_>, row: &Row) -> Result<Row> {
    let other = read::find_by(
        tx,
        MODEL,
        &row.region,
        "link",
        field(row, "peerGatewayId")?,
        &row.id,
        "id",
    )?;
    if field(&other, "peerGatewayId")? != row.parent || other.parent == row.parent {
        return Err(store::Error::Invalid("inconsistent RTB link pair").into());
    }
    Ok(other)
}

pub(super) fn answerable(row: &Row) -> Result<()> {
    if field(row, "direction")? != "RESPONSE" {
        return Err(Failure::from(Fault::invalid(
            "Only the responder gateway that received a link request can accept or reject it.",
        ))
        .into());
    }
    let status = field(row, "status")?;
    if status != "REQUESTED" {
        return Err(Failure::from(Fault {
            kind: "conflict".into(),
            message: format!(
                "The link is {status}; only a REQUESTED link can be accepted or rejected."
            ),
        })
        .into());
    }
    Ok(())
}

pub(super) fn answer(tx: &Transaction<'_>, row: &Row) -> Result<()> {
    let mut other = peer(tx, row)?;
    for key in ["status", "updatedAt"] {
        other
            .document
            .insert(key.into(), Raw::String(field(row, key)?.into()));
    }
    write::update_row(tx, &other)?;
    Ok(())
}

pub(crate) fn unlink(tx: &Transaction<'_>, row: &Row) -> Result<()> {
    write::delete_row(tx, &peer(tx, row)?)?;
    Ok(())
}

pub(super) fn counts(db: &Connection, row: &Row, out: &mut Fields) -> Result<()> {
    let links = read::list(db, MODEL, &row.region, "link", &row.id)?;
    let active = links
        .iter()
        .filter(|r| matches!(r.document.get("status"), Some(Raw::String(s)) if s == "ACTIVE"))
        .count();
    out.insert(
        "totalLinksCount".into(),
        Raw::Number(links.len().to_string()),
    );
    out.insert("activeLinksCount".into(), Raw::Number(active.to_string()));
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-rtbfabric")))]
#[test]
fn control_plane_and_seven_day_response_window() {
    let service = crate::load(MODEL).unwrap();
    assert_eq!(service.model().operations.len(), 20);
    for name in service.model().routes.keys() {
        assert_eq!(
            super::supported(&service, name),
            service.model().operations.contains_key(name),
            "{name}"
        );
    }
    let mut row = Row {
        document: crate::raw::json_object(
            br#"{"direction":"RESPONSE","status":"REQUESTED","createdAt":"1970-01-01T00:00:00Z"}"#,
        )
        .unwrap(),
        ..Row::default()
    };
    let end = OffsetDateTime::UNIX_EPOCH + Duration::days(7);
    at(&mut row, end - Duration::milliseconds(1));
    answerable(&row).unwrap();
    at(&mut row, end);
    assert_eq!(field(&row, "status").unwrap(), "FAILED");
    assert!(answerable(&row).is_err());
}
