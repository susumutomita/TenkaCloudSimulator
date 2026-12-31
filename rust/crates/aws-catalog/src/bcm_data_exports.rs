//! Local export definitions only. The query and destination are inert metadata.
use crate::{
    Service,
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use serde_json::Value;

pub(crate) fn handles_update(service: &Service, spec: &Value) -> bool {
    service.definition().model == "bcm-data-exports"
        && spec["Kind"] == "update"
        && spec["Name"] == "UpdateExport"
        && spec["Resource"] == "export"
        && spec["From"] == "Export"
        && spec["Lookup"] == "ExportArn"
        && spec["Replaces"] == true
        && spec["Check"] == "bcm-data-exports.UpdateExport.check"
        && spec["Merged"] == "bcm-data-exports.UpdateExport.merged"
}

pub(crate) fn create(input: &Fields) -> Result<(), Failure> {
    let statement = match input.get("Export") {
        Some(Raw::Object(export)) => export.get("DataQuery"),
        _ => None,
    };
    if let Some(Raw::Object(query)) = statement
        && let Some(Raw::String(sql)) = query.get("QueryStatement")
    {
        let mut words = sql.split_whitespace();
        if words
            .next()
            .is_some_and(|word| word.eq_ignore_ascii_case("select"))
            && words.next().is_some()
        {
            return Ok(());
        }
    }
    Err(Fault::invalid("QueryStatement must be a SELECT statement.").into())
}

pub(crate) fn update(input: &Fields) -> Result<(), Failure> {
    create(input)?;
    // The common update treats the lookup member as passive after flattening.
    if let Some(Raw::Object(export)) = input.get("Export")
        && let Some(arn) = export.get("ExportArn")
        && Some(arn) != input.get("ExportArn")
    {
        return Err(Fault::invalid("The ExportArn of Export must equal ExportArn.").into());
    }
    Ok(())
}

pub(crate) fn refresh_summary(document: &mut Fields) -> Option<()> {
    let name = document.get("Name")?.clone();
    document.insert("ExportName".into(), name);
    Some(())
}

#[cfg(test)]
#[test]
fn bcm_data_exports_definition_and_summary() {
    let input =
        crate::raw::json_object(br#"{"Export":{"DataQuery":{"QueryStatement":"  Select 1"}}}"#)
            .unwrap();
    assert!(create(&input).is_ok());
    let input = crate::raw::json_object(br#"{"ExportArn":"local","Export":{"ExportArn":"local","Name":"costs","DataQuery":{"QueryStatement":"SELECT 2"}}}"#).unwrap();
    assert!(update(&input).is_ok());
    let mut document =
        crate::raw::json_object(br#"{"Name":"costs","ExportName":"previous"}"#).unwrap();
    refresh_summary(&mut document).unwrap();
    assert_eq!(document["ExportName"], document["Name"]);
}
