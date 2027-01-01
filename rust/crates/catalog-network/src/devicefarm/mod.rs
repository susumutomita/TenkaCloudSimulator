//! Device Farm project deletion. The shared delete transaction handles
//! authorization, the project generation and the cascade to its children.
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, fault, internal},
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{Row, read},
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) const HOOKS: &[Attachment] = &[
    (
        "devicefarm.DeleteProject.checkInUse",
        Hook::Stored(check_project),
    ),
    ("devicefarm.Resources.run.at", Hook::At(at)),
];

fn check_project(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    project: &mut Row,
) -> Result<()> {
    // The catalog scopes child rows by parent ID. Require the same
    // account and project in each ARN before the shared cascade runs.
    let scope = format!("arn:aws:devicefarm:{}:{}", project.region, q.env.account);
    if project.id.is_empty() || project.arn != format!("{scope}:project:{}", project.id) {
        return Err(internal().into());
    }
    for (kind, resource) in [
        ("run", "run"),
        ("devicePool", "devicepool"),
        ("upload", "upload"),
    ] {
        for child in read::list(tx, &project.service, &project.region, kind, &project.id)? {
            if child.arn != format!("{scope}:{resource}:{}/{}", project.id, child.id) {
                return Err(internal().into());
            }
            if kind == "run" && !ended(&child.document, q.env.now) {
                return Err(fault(
                    "validation",
                    "ArgumentException",
                    format!(
                        "A project with an active run cannot be deleted; stop {} first.",
                        child.arn
                    ),
                )
                .into());
            }
        }
    }
    Ok(())
}

// The local simulator has no devices. Go's dfRunAt projects a waiting
// run as completed after five minutes without changing the stored row.
fn expired(doc: &Fields, now: OffsetDateTime) -> Option<OffsetDateTime> {
    if !matches!(doc.get("status"), Some(Raw::String(status)) if status == "PENDING_DEVICE") {
        return None;
    }
    let Raw::String(created) = doc.get("created")? else {
        return None;
    };
    OffsetDateTime::parse(created, &Rfc3339)
        .ok()?
        .checked_add(Duration::minutes(5))
        .filter(|end| now >= *end)
}

fn ended(doc: &Fields, now: OffsetDateTime) -> bool {
    matches!(doc.get("status"), Some(Raw::String(status)) if status == "COMPLETED")
        || expired(doc, now).is_some()
}

fn at(doc: &mut Fields, now: OffsetDateTime) {
    if let Some(end) = expired(doc, now) {
        for (key, value) in [
            ("status", "COMPLETED"),
            ("result", "ERRORED"),
            (
                "message",
                "The simulator has no device: the run never started and no test ran.",
            ),
        ] {
            doc.insert(key.into(), Raw::String(value.into()));
        }
        doc.insert(
            "stopped".into(),
            Raw::String(tenka_sim_aws_catalog::value::stamp::format(end)),
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pending_run_expires_at_the_deadline() {
        let mut doc = Fields::new();
        doc.insert("status".into(), Raw::String("PENDING_DEVICE".into()));
        let created = "2026-01-01T00:00:00.123456789Z";
        doc.insert("created".into(), Raw::String(created.into()));
        let end = OffsetDateTime::parse(created, &Rfc3339).unwrap() + Duration::minutes(5);
        assert!(!ended(&doc, end - Duration::nanoseconds(1)));
        assert!(ended(&doc, end));
        at(&mut doc, end + Duration::minutes(1));
        assert_eq!(doc["status"], Raw::String("COMPLETED".into()));
        assert_eq!(doc["result"], Raw::String("ERRORED".into()));
        assert_eq!(
            doc["stopped"],
            Raw::String("2026-01-01T00:05:00.123456789Z".into())
        );
    }

    #[test]
    fn only_known_terminal_states_allow_deletion() {
        let now = OffsetDateTime::UNIX_EPOCH;
        let mut doc = Fields::new();
        assert!(!ended(&doc, now));
        for status in ["RUNNING", "PENDING_DEVICE"] {
            doc.insert("status".into(), Raw::String(status.into()));
            assert!(!ended(&doc, now));
        }
        doc.insert("created".into(), Raw::String("unknown".into()));
        assert!(!ended(&doc, now));
        doc.insert("status".into(), Raw::String("COMPLETED".into()));
        assert!(ended(&doc, now));
    }
}
