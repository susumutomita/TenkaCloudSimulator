//! Workgroup and catalog settings only. No query execution or connector provisioning.
use super::{Failure, Fault, Fields, Lookup, Row, references, store};
use crate::raw::Raw;
use serde_json::Value;

pub(super) fn workgroup(input: &Fields) -> Result<(), Failure> {
    if references::ref_items(
        input,
        "Configuration.ManagedQueryResultsConfiguration.Enabled",
    )
    .contains(&&Raw::Bool(true))
        && references::ref_values(input, "Configuration.ResultConfiguration.OutputLocation")
            .iter()
            .any(|s| !s.is_empty())
    {
        return Err(Fault::invalid("A workgroup cannot have ResultConfiguration.OutputLocation when ManagedQueryResultsConfiguration.Enabled is true.").into());
    }
    Ok(())
}
pub(super) fn catalog(input: &Fields) -> Result<(), Failure> {
    if matches!(input.get("Type"),Some(Raw::String(t)) if t=="FEDERATED") {
        return Err(Failure {
            fault: Fault::invalid(
                "FEDERATED data catalogs provision connectors, which the simulator does not run.",
            ),
            code: Some("InvalidRequestException".into()),
            fields: Fields::new(),
        });
    }
    Ok(())
}
pub(crate) fn delete_hook(model: &str, spec: &Value) -> bool {
    model == "athena"
        && spec["Name"] == "DeleteWorkGroup"
        && spec["Resource"] == "workGroup"
        && spec["Kind"] == "delete"
        && spec["Lookup"] == "WorkGroup"
        && spec["CheckInUse"] == "athena.DeleteWorkGroup.checkInUse"
}

// Called after authorization inside the same transaction as the generation-guarded delete.
// The existing foreign key removes any remaining history with the workgroup.
pub(crate) fn check_history(
    tx: &rusqlite::Transaction<'_>,
    q: &Lookup<'_, '_, '_, '_>,
    row: &Row,
) -> references::Result<()> {
    if q.input.get("RecursiveDeleteOption") == Some(&Raw::Bool(true)) {
        return Ok(());
    }
    let cutoff = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) - 45 * 86_400_000;
    let cutoff = i64::try_from(cutoff)
        .map_err(|_| store::Error::Invalid("invalid Athena history cutoff"))?;
    let count: i64 = tx
        .query_row(
            "SELECT count(*) FROM aws_athena_executions WHERE workgroup=? AND submitted_ms>?",
            (&row.arn, cutoff),
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if count > 0 {
        return Err(Failure::from(Fault::invalid(format!("WorkGroup {} is not empty: it contains {count} query executions. Set RecursiveDeleteOption to delete them with the workgroup.",row.name))).into());
    }
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-athena")))]
#[test]
fn settings_only() {
    let service = crate::load("athena").unwrap();
    let settings = [
        "CreateWorkGroup",
        "GetWorkGroup",
        "ListWorkGroups",
        "UpdateWorkGroup",
        "DeleteWorkGroup",
        "CreateDataCatalog",
        "GetDataCatalog",
        "ListDataCatalogs",
        "UpdateDataCatalog",
        "DeleteDataCatalog",
        "TagResource",
        "UntagResource",
        "ListTagsForResource",
    ];
    for name in service.model().routes.keys() {
        assert_eq!(
            super::supported(&service, name),
            settings.contains(&name.as_str()),
            "{name}"
        );
    }
}
