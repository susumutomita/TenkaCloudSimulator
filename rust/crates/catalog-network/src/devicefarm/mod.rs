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

pub(super) const HOOKS: &[Attachment] = &[(
    "devicefarm.DeleteProject.checkInUse",
    Hook::Stored(check_project),
)];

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
fn ended(doc: &Fields, now: OffsetDateTime) -> bool {
    match doc.get("status") {
        Some(Raw::String(status)) if status == "COMPLETED" => true,
        Some(Raw::String(status)) if status == "PENDING_DEVICE" => {
            let Some(Raw::String(created)) = doc.get("created") else {
                return false;
            };
            OffsetDateTime::parse(created, &Rfc3339)
                .ok()
                .and_then(|start| start.checked_add(Duration::minutes(5)))
                .is_some_and(|end| now >= end)
        }
        _ => false,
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
