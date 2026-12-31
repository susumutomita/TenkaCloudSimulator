//! App instance users are local metadata. The existing foreign key removes
//! dependent users when the shared app instance lifecycle deletes a parent.
use super::Input;
use crate::{
    Service,
    dispatch::Fields,
    lookup::Lookup,
    members::text,
    mutation,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Error::Database, page},
    value::{Canonical, Failure},
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::Value;

pub(super) fn handles(service: &Service, spec: &Value) -> bool {
    if service.definition().model != "chime-sdk-identity" || spec["Kind"] != "native" {
        return false;
    }
    let name = text(spec, "Name");
    let count = match name {
        "CreateAppInstanceUser"
            if spec["Check"] == "chime-sdk-identity.CreateAppInstanceUser.check" =>
        {
            4
        }
        "DescribeAppInstanceUser" | "DeleteAppInstanceUser" | "ListAppInstanceUsers" => 3,
        _ => return false,
    };
    spec.as_object().is_some_and(|o| o.len() == count)
        && text(spec, "Handle") == format!("chime-sdk-identity.{name}.handle")
}

fn bad(message: &str) -> Failure {
    let mut err = Failure::from(Fault::invalid(message));
    err.code = Some("BadRequestException".into());
    err
}

pub(super) fn app_check(fields: &Fields) -> std::result::Result<(), Failure> {
    no_tags(fields)?;
    if string(fields, "Metadata").is_some_and(|s| s.len() > 1024) {
        return Err(bad(
            "AppInstance metadata must be at most 1024 UTF-8 bytes.",
        ));
    }
    Ok(())
}

fn no_tags(fields: &Fields) -> std::result::Result<(), Failure> {
    if fields.contains_key("Tags") {
        return Err(bad(
            "Tags are not supported here: the shared Amazon Chime SDK tag operations are served by the voice model only.",
        ));
    }
    Ok(())
}

fn string<'a>(f: &'a Fields, key: &str) -> Option<&'a str> {
    match f.get(key) {
        Some(Raw::String(s)) => Some(s),
        _ => None,
    }
}

pub(super) fn user_check(fields: &Fields) -> std::result::Result<(), Failure> {
    no_tags(fields)?;
    if fields.contains_key("ExpirationSettings") {
        return Err(bad(
            "ExpirationSettings is not supported: the simulator deletes no AppInstanceUser on a schedule.",
        ));
    }
    if string(fields, "Name").is_some_and(|s| s.chars().any(|c| c.is_ascii_control())) {
        return Err(bad("Name must not contain control characters."));
    }
    if let Some(s) = string(fields, "Metadata") {
        if s.len() > 1024 {
            return Err(bad("Metadata must be at most 1024 UTF-8 bytes."));
        }
        if s.contains('\0') {
            return Err(bad("Metadata must not contain NUL characters."));
        }
    }
    Ok(())
}

fn required<'a>(f: &'a Fields, key: &str) -> Result<&'a str> {
    string(f, key).ok_or_else(|| bad("Missing required Chime identity member.").into())
}

fn fault(kind: &str, message: &str) -> Failure {
    Fault {
        kind: kind.into(),
        message: message.into(),
    }
    .into()
}

fn parent(db: &Connection, region: &str, instance: &str) -> Result<()> {
    let exists: bool = db
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
            WHERE service='chime-sdk-identity' AND kind='appInstance' AND region=? AND arn=?)",
            [region, instance],
            |r| r.get(0),
        )
        .map_err(Database)?;
    if !exists {
        return Err(fault("notfound", "The AppInstance does not exist.").into());
    }
    Ok(())
}

pub(super) fn users(q: &mut Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    match q.call.name {
        "CreateAppInstanceUser" => create(q, input),
        "ListAppInstanceUsers" => list(q),
        "DescribeAppInstanceUser" | "DeleteAppInstanceUser" => {
            let arn = required(q.input, "AppInstanceUserArn")?;
            q.auth.authorize(arn)?;
            if q.call.name == "DescribeAppInstanceUser" {
                return describe(q.db, q.env.region, arn);
            }
            let tx = mutation::begin(q.call.request, q.db)?;
            if tx
                .execute(
                    "DELETE FROM aws_chime_app_users WHERE arn=? AND region=?",
                    [arn, q.env.region],
                )
                .map_err(Database)?
                == 0
            {
                return Err(missing().into());
            }
            mutation::commit(q.call.request, tx)?;
            Ok(Fields::new())
        }
        _ => Err(store::Error::Invalid("unknown Chime identity operation").into()),
    }
}

fn missing() -> Failure {
    fault("notfound", "The AppInstanceUser does not exist.")
}

fn create(q: &mut Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    q.auth.authorize("*")?;
    let instance = required(q.input, "AppInstanceArn")?;
    let arn = format!(
        "{instance}/user/{}",
        required(q.input, "AppInstanceUserId")?
    );
    let fingerprint = store::fingerprint(input, &[]).map_err(Failure::from)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    parent(&tx, q.env.region, instance)?;
    let prior: Option<String> = tx
        .query_row(
            "SELECT fingerprint FROM aws_chime_app_users WHERE arn=?",
            [&arn],
            |row| row.get(0),
        )
        .optional()
        .map_err(Database)?;
    if let Some(prior) = prior {
        if prior != fingerprint {
            return Err(fault("conflict", "The AppInstanceUser already exists.").into());
        }
    } else {
        let count: i64 = tx
            .query_row(
                "SELECT count(*) FROM aws_chime_app_users WHERE app_instance=?",
                [instance],
                |row| row.get(0),
            )
            .map_err(Database)?;
        if count >= 100_000 {
            return Err(fault(
                "limit",
                "The AppInstance already has 100,000 AppInstanceUsers.",
            )
            .into());
        }
        let ms = i64::try_from(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
            .map_err(|_| store::Error::Invalid("invalid Chime timestamp"))?;
        tx.execute(
            "INSERT INTO aws_chime_app_users
            (arn,app_instance,region,name,metadata,token,fingerprint,created_ms,updated_ms)
             VALUES(?,?,?,?,?,?,?,?,?)",
            params![
                arn,
                instance,
                q.env.region,
                required(q.input, "Name")?,
                string(q.input, "Metadata"),
                required(q.input, "ClientRequestToken")?,
                fingerprint,
                ms,
                ms,
            ],
        )
        .map_err(Database)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([(
        "AppInstanceUserArn".into(),
        Raw::String(arn),
    )]))
}

fn summary(row: &rusqlite::Row<'_>) -> rusqlite::Result<Fields> {
    let mut out = Fields::from([
        ("AppInstanceUserArn".into(), Raw::String(row.get(0)?)),
        ("Name".into(), Raw::String(row.get(1)?)),
    ]);
    if let Some(metadata) = row.get(2)? {
        out.insert("Metadata".into(), Raw::String(metadata));
    }
    Ok(out)
}

fn describe(db: &Connection, region: &str, arn: &str) -> Result<Fields> {
    let (mut user, created, updated): (Fields, i64, i64) = db
        .query_row(
            "SELECT arn,name,metadata,created_ms,updated_ms FROM aws_chime_app_users
            WHERE arn=? AND region=?",
            [arn, region],
            |row| Ok((summary(row)?, row.get(3)?, row.get(4)?)),
        )
        .optional()
        .map_err(Database)?
        .ok_or_else(missing)?;
    for (key, ms) in [
        ("CreatedTimestamp", created),
        ("LastUpdatedTimestamp", updated),
    ] {
        let date = time::OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
            .map_err(|_| store::Error::Invalid("invalid Chime timestamp"))?;
        user.insert(
            key.into(),
            Canonical::Timestamp(date).stored().map_err(Failure::from)?,
        );
    }
    Ok(Fields::from([(
        "AppInstanceUser".into(),
        Raw::Object(user),
    )]))
}

fn list(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let instance = required(q.input, "AppInstanceArn")?;
    q.auth.authorize(&format!("{instance}/user/*"))?;
    let limit = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n
            .parse::<i64>()
            .ok()
            .filter(|n| (1..=50).contains(n))
            .ok_or_else(|| bad("Invalid MaxResults."))?,
        None => 50,
        _ => return Err(bad("Invalid MaxResults.").into()),
    };
    let mut after = match string(q.input, "NextToken") {
        Some(token) => page::page_after(token, q.call.name, q.env.region, instance)
            .ok_or_else(|| bad("The NextToken does not belong to this request."))?,
        None => 0,
    };
    let tx = q.db.unchecked_transaction().map_err(Database)?;
    parent(&tx, q.env.region, instance)?;
    let mut stmt = tx
        .prepare(
            "SELECT arn,name,metadata,seq FROM aws_chime_app_users
            WHERE app_instance=? AND seq>? ORDER BY seq LIMIT ?",
        )
        .map_err(Database)?;
    let mut rows = stmt
        .query(params![instance, after, limit + 1])
        .map_err(Database)?;
    let mut out = Fields::from([("AppInstanceArn".into(), Raw::String(instance.into()))]);
    let mut users = Vec::new();
    while let Some(row) = rows.next().map_err(Database)? {
        if users.len() == limit as usize {
            out.insert(
                "NextToken".into(),
                Raw::String(page::page_token(q.call.name, q.env.region, instance, after)),
            );
            break;
        }
        users.push(Raw::Object(summary(row).map_err(Database)?));
        after = row.get(3).map_err(Database)?;
    }
    out.insert("AppInstanceUsers".into(), Raw::Array(users));
    Ok(out)
}

#[cfg(all(
    test,
    any(feature = "all-services", feature = "service-chime-sdk-identity")
))]
#[test]
fn app_and_user_operations_are_registered_together() {
    let service = crate::load("chime-sdk-identity").unwrap();
    for name in [
        "CreateAppInstance",
        "DescribeAppInstance",
        "ListAppInstances",
        "UpdateAppInstance",
        "DeleteAppInstance",
        "CreateAppInstanceUser",
        "DescribeAppInstanceUser",
        "ListAppInstanceUsers",
        "DeleteAppInstanceUser",
    ] {
        assert!(super::supported(&service, name), "{name}");
    }
}
