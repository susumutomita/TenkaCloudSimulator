//! B2B Data Interchange partnership metadata. No job or storage access.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};

pub(super) fn partnership_capabilities(input: &Fields) -> Result<(), Failure> {
    // The model requires capabilities on create. Omission during an update
    // preserves the stored associations.
    if let Some(value) = input.get("capabilities")
        && !matches!(value, Raw::Array(ids) if !ids.is_empty())
    {
        return Err(Failure {
            fault: Fault::invalid("Specify at least one trading capability for the partnership."),
            code: Some("ValidationException".into()),
            fields: Fields::new(),
        });
    }
    Ok(())
}

#[test]
fn b2bi_associations_and_name_only_update() {
    let create = crate::raw::json_object(
        br#"{"name":"sample","capabilities":["ca-abcdefghijklmnopqrstuvwxy"]}"#,
    )
    .unwrap();
    let rename = crate::raw::json_object(br#"{"name":"updated"}"#).unwrap();
    assert!(partnership_capabilities(&create).is_ok());
    assert!(partnership_capabilities(&rename).is_ok());
}
