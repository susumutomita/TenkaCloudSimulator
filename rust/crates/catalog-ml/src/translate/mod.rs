//! Translate ImportTerminology uses the decoded blob before catalog storage.
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    raw::Fault,
    value::{Canonical, Failure},
};
use tenka_sim_rules::aws::translate::terminology_file;

fn text(value: Option<&Canonical>) -> &str {
    match value {
        Some(Canonical::String(value)) => value,
        _ => "",
    }
}

/// Transform the shape-checked request only after validating the entire file.
/// Leave unrelated properties intact for the catalog's merge on re-import.
pub fn import_terminology(input: &mut BTreeMap<String, Canonical>) -> Result<(), Failure> {
    let data = match input.get("TerminologyData") {
        Some(Canonical::Object(data)) => Some(data),
        _ => None,
    };
    let field = |key: &str| data.and_then(|fields| fields.get(key));
    let file = match field("File") {
        Some(Canonical::Blob(bytes)) => bytes.as_slice(),
        _ => &[],
    };
    let p = terminology_file(file, text(field("Format")), text(field("Directionality"))).map_err(
        |message| {
            let mut failure = Failure::from(Fault::invalid(message));
            failure.code = Some("InvalidParameterValueException".into());
            failure
        },
    )?;
    let properties = [
        (
            "SourceLanguageCode",
            Canonical::String(p.source_language_code.into()),
        ),
        (
            "TargetLanguageCodes",
            Canonical::Array(
                p.target_language_codes
                    .into_iter()
                    .map(|v| Canonical::String(v.into()))
                    .collect(),
            ),
        ),
        ("TermCount", Canonical::Integer(p.term_count as i64)),
        (
            "SkippedTermCount",
            Canonical::Integer(p.skipped_term_count as i64),
        ),
        ("SizeBytes", Canonical::Integer(p.size_bytes as i64)),
        ("Format", Canonical::String(p.format.into())),
        ("Directionality", Canonical::String(p.directionality.into())),
    ];
    input.remove("TerminologyData");
    input.remove("MergeStrategy");
    input.extend(properties.map(|(name, value)| (name.into(), value)));
    Ok(())
}
