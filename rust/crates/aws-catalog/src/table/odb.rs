//! Oracle Database@AWS configuration records. No infrastructure is provisioned.
use super::{Failure, Fault, Fields, Lookup, Row, Service, references, store, text};
use crate::raw::Raw;
use serde_json::Value;
mod clusters;
mod validation;
pub(super) use clusters::run;
pub(super) use validation::{display_name, infrastructure, network};

const NETWORK: &str = "odbNetwork";
const INFRA: &str = "cloudExadataInfrastructure";
const VM: &str = "cloudVmCluster";
const AUTO: &str = "cloudAutonomousVmCluster";
const REASON: &str = "Not provisioned: the simulator has no Oracle Cloud Infrastructure backend, so no OCI resource was created.";

fn string<'a>(input: &'a Fields, key: &str) -> &'a str {
    match input.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
pub(crate) fn project(s: &Service, res: &Value) -> bool {
    s.definition().model == "odb"
        && matches!(
            (text(res, "Kind"), text(res, "ProjectResponse")),
            (NETWORK, "odb.Resources.odbNetwork.projectResponse")
                | (
                    INFRA,
                    "odb.Resources.cloudExadataInfrastructure.projectResponse"
                )
        )
}
pub(crate) fn status(doc: &mut Fields) {
    doc.insert("status".into(), Raw::String("FAILED".into()));
    doc.insert("statusReason".into(), Raw::String(REASON.into()));
}

pub(crate) fn handles(s: &Service, op: &Value) -> bool {
    if s.definition().model != "odb" {
        return false;
    }
    let name = text(op, "Name");
    let (key, site) = match (name, text(op, "Kind"), text(op, "Resource")) {
        ("DeleteOdbNetwork", "delete", NETWORK)
        | ("DeleteCloudExadataInfrastructure", "delete", INFRA) => ("CheckInUse", "checkInUse"),
        (
            "CreateCloudVmCluster"
            | "CreateCloudAutonomousVmCluster"
            | "DeleteCloudVmCluster"
            | "DeleteCloudAutonomousVmCluster",
            "native",
            "",
        )
        | ("GetCloudVmCluster", "read", VM)
        | ("GetCloudAutonomousVmCluster", "read", AUTO)
        | ("ListCloudVmClusters", "list", VM)
        | ("ListCloudAutonomousVmClusters", "list", AUTO) => ("Handle", "handle"),
        _ => return false,
    };
    op[key] == format!("odb.{name}.{site}")
        && op
            .as_object()
            .is_some_and(|m| m.iter().all(|(k, v)| k == key || !s.is_callback(v)))
}

fn refusal(kind: &str, code: &str, message: String) -> Failure {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message,
        },
        code: Some(code.into()),
        fields: Fields::new(),
    }
}
fn identified(mut err: Failure, kind: &str, id: &str) -> Failure {
    err.fields
        .insert("resourceId".into(), Raw::String(id.into()));
    err.fields
        .insert("resourceType".into(), Raw::String(kind.into()));
    err
}
pub(super) fn details(q: &Lookup<'_, '_, '_, '_>, mut err: Failure) -> Failure {
    if !err.fields.is_empty() {
        return err;
    }
    let op = q.call.spec;
    let kind = match text(op, "Resource") {
        "" if q.call.name.contains("AutonomousVmCluster") => AUTO,
        "" if q.call.name.contains("VmCluster") => VM,
        "" => "resource",
        other => other,
    };
    let id = [
        text(op, "Lookup"),
        "resourceArn",
        "cloudExadataInfrastructureId",
        "odbNetworkId",
    ]
    .iter()
    .find_map(|k| match q.input.get(*k) {
        Some(Raw::String(v)) => Some(v.as_str()),
        _ => None,
    })
    .unwrap_or_default();
    match err.fault.kind.as_str() {
        "notfound" | "conflict" | "dependents" | "mismatch" | "stale" => identified(err, kind, id),
        "limit" | "tags" => {
            err.fields
                .insert("quotaCode".into(), Raw::String("simulator-limit".into()));
            identified(err, kind, id)
        }
        "validation" | "unsupported" | "token" => {
            err.fields
                .insert("reason".into(), Raw::String("fieldValidationFailed".into()));
            err
        }
        _ => err,
    }
}

pub(crate) fn in_use(tx: &rusqlite::Transaction<'_>, target: &Row) -> references::Result<()> {
    let key = format!("{}Id", target.kind);
    for kind in [VM, AUTO] {
        for row in store::read::list(tx, "odb", &target.region, kind, "")? {
            if string(&row.document, &key) != target.id {
                continue;
            }
            let message = format!(
                "The {} {} is used by {kind} {}; delete the cluster first.",
                target.kind, target.id, row.id
            );
            if target.kind == NETWORK {
                let mut err = refusal("validation", "ValidationException", message);
                err.fields
                    .insert("reason".into(), Raw::String("other".into()));
                return Err(err.into());
            }
            return Err(identified(
                refusal("conflict", "ConflictException", message),
                &target.kind,
                &target.id,
            )
            .into());
        }
    }
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-odb")))]
#[test]
fn only_pinned_operations() {
    let s = crate::load("odb").unwrap();
    for name in s.model().routes.keys() {
        assert_eq!(
            super::supported(&s, name),
            s.model().operations.contains_key(name),
            "{name}"
        );
    }
}
