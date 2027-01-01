//! The shape of a job request, before authorization. Only the two job types
//! between S3 and a revision are served. Every other member is refused.
use super::{TEXT_BYTES, printable};
use tenka_sim_aws_catalog::{
    attach::{Checked, refuse, text},
    dispatch::Fields,
    raw::Raw,
};

const JOB_ASSETS: usize = 4;

#[derive(Clone, Copy, PartialEq)]
pub(super) enum Kind {
    Import,
    Export,
}
impl Kind {
    pub fn parse(text: &str) -> Option<Self> {
        match text {
            "IMPORT_ASSETS_FROM_S3" => Some(Self::Import),
            "EXPORT_ASSETS_TO_S3" => Some(Self::Export),
            _ => None,
        }
    }
    pub fn name(self) -> &'static str {
        match self {
            Self::Import => "IMPORT_ASSETS_FROM_S3",
            Self::Export => "EXPORT_ASSETS_TO_S3",
        }
    }
    pub fn member(self) -> &'static str {
        match self {
            Self::Import => "ImportAssetsFromS3",
            Self::Export => "ExportAssetsToS3",
        }
    }
    fn list(self) -> &'static str {
        match self {
            Self::Import => "AssetSources",
            Self::Export => "AssetDestinations",
        }
    }
    /// The sources or destinations of a job body.
    pub fn entries(self, body: &Fields) -> Vec<&Fields> {
        match body.get(self.list()) {
            Some(Raw::Array(items)) => items
                .iter()
                .filter_map(|item| match item {
                    Raw::Object(entry) => Some(entry),
                    _ => None,
                })
                .collect(),
            _ => Vec::new(),
        }
    }
}

/// The body of a job in its details.
pub(super) fn body(details: &Fields, kind: Kind) -> Option<&Fields> {
    match details.get(kind.member()) {
        Some(Raw::Object(body)) => Some(body),
        _ => None,
    }
}

pub(super) fn check(input: &mut Fields) -> Checked {
    let refuse = |message: String| Err(refuse("ValidationException", message));
    let Some(kind) = Kind::parse(text(input, "Type")) else {
        return refuse(
            "Only IMPORT_ASSETS_FROM_S3 and EXPORT_ASSETS_TO_S3 jobs are supported by the simulator."
                .into(),
        );
    };
    let none = Fields::new();
    let details = match input.get("Details") {
        Some(Raw::Object(details)) => details,
        _ => &none,
    };
    let Some(body) = body(details, kind).filter(|_| details.len() == 1) else {
        return refuse(format!(
            "Details must contain exactly the {} member for this job type.",
            kind.member()
        ));
    };
    if body.contains_key("Encryption") {
        return refuse(
            "Server-side encryption options are not supported by the simulator's local S3 export."
                .into(),
        );
    }
    let entries = kind.entries(body);
    if !(1..=JOB_ASSETS).contains(&entries.len()) {
        let entry = match kind {
            Kind::Import => "source",
            Kind::Export => "destination",
        };
        return refuse(format!(
            "A job must name 1-{JOB_ASSETS} {entry}s in the simulator."
        ));
    }
    for entry in entries {
        if !printable(text(entry, "Bucket"), 255) {
            return refuse("Bucket must be 1-255 bytes of printable UTF-8.".into());
        }
        if (kind == Kind::Import || entry.contains_key("Key"))
            && !printable(text(entry, "Key"), TEXT_BYTES)
        {
            return refuse(format!(
                "Key must be 1-{TEXT_BYTES} bytes of printable UTF-8."
            ));
        }
    }
    Ok(())
}
