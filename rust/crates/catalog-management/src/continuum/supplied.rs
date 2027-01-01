//! The operator's file of vulnerabilities. The simulator holds no package or
//! vulnerability data of its own.
use super::{
    packages::{Identity, Package},
    rules::{Facts, Severity},
};
use tenka_sim_aws_catalog::{
    attach::{operator, text},
    dispatch::Fields,
    lookup::Lookup,
    model::Model,
    operator::document,
    raw::Raw,
    references::Result,
    value::decode,
};

/// The option that names the operator's file.
pub const FILE: &str = "continuum-package-file";
const WHAT: &str = "Continuum package file";
/// Keeps the evidence of one decision inside the official maximum of a list of
/// vulnerability IDs.
const LIMIT: usize = 1024;

pub(super) struct Vulnerability {
    pub id: String,
    severity: Severity,
    kev: bool,
    malicious: bool,
    /// The members that `GetVulnerability` returns.
    pub record: Fields,
    affected: Vec<Identity>,
}

/// Refuse a file that the service could not serve, before the start. A file
/// with any invalid content is refused whole.
pub fn check(data: &[u8]) -> std::result::Result<(), String> {
    let service = tenka_sim_aws_catalog::load("continuum").map_err(|error| error.to_string())?;
    read(service.model(), data).map(|_| ())
}

/// What the operator of this process gave.
pub(super) fn vulnerabilities(q: &Lookup<'_, '_, '_, '_>) -> Result<Vec<Vulnerability>> {
    match operator(q).files.get(FILE) {
        Some(data) => read(q.call.service.model(), data)
            .map_err(|_| tenka_sim_aws_catalog::authorize::internal().into()),
        None => Ok(Vec::new()),
    }
}

fn read(model: &Model, data: &[u8]) -> std::result::Result<Vec<Vulnerability>, String> {
    let mut document = document(WHAT, data).map_err(|error| error.to_string())?;
    let list = match document.remove("vulnerabilities") {
        Some(Raw::Array(list)) if document.is_empty() && list.len() <= LIMIT => list,
        _ => {
            return Err(format!(
                "{WHAT} must hold one list, vulnerabilities, of at most {LIMIT} objects"
            ));
        }
    };
    let mut out: Vec<Vulnerability> = Vec::with_capacity(list.len());
    for (at, item) in list.into_iter().enumerate() {
        let at = format!("{WHAT}: vulnerabilities[{at}]");
        let Raw::Object(item) = item else {
            return Err(format!("{at}: expected an object"));
        };
        let one = Vulnerability::read(model, &at, item)?;
        if out.iter().any(|other| other.id == one.id) {
            return Err(format!("{at}: {} is listed twice", one.id));
        }
        out.push(one);
    }
    Ok(out)
}

impl Vulnerability {
    fn read(model: &Model, at: &str, mut own: Fields) -> std::result::Result<Self, String> {
        let decoded = |shape: &str, value: &Raw, at: &str| {
            decode(model, shape, value, at, &Default::default())
                .and_then(|value| value.stored().map_err(Into::into))
                .map_err(|refused| refused.fault.message)
        };
        let kev = match own.remove("kev") {
            None => false,
            Some(Raw::Bool(kev)) => kev,
            Some(_) => return Err(format!("{at}: kev must be true or false")),
        };
        let severity = own.remove("severity");
        if let Some(severity) = &severity {
            decoded("InspectorSeverity", severity, &format!("{at}.severity"))?;
        }
        let list = match own.remove("affected") {
            Some(Raw::Array(list)) if !list.is_empty() => list,
            _ => {
                return Err(format!(
                    "{at}: affected must be a list of at least one package"
                ));
            }
        };
        let mut affected = Vec::with_capacity(list.len());
        for (one, item) in list.iter().enumerate() {
            let at = format!("{at}.affected[{one}]");
            let Raw::Object(package) = decoded("PackageIdentity", item, &at)? else {
                return Err(format!("{at}: expected an object"));
            };
            let package = Identity::read(&at, &package)
                .map_err(|refused| format!("{at}: {}", refused.fault.message))?;
            affected.push(package);
        }
        // The rest is what GetVulnerability returns, so its shape decides.
        let record = decoded("GetVulnerabilityResponse", &Raw::Object(own), at)?;
        let Raw::Object(mut record) = record else {
            return Err(format!("{at}: expected an object"));
        };
        let severity = match severity {
            Some(Raw::String(severity)) => {
                let shown = match severity.as_str() {
                    "UNTRIAGED" => "UNKNOWN",
                    rated => rated,
                };
                record.insert("severity".into(), Raw::String(shown.into()));
                Severity::read(&severity).unwrap_or_default()
            }
            _ => Severity::Unknown,
        };
        Ok(Self {
            id: text(&record, "id").into(),
            malicious: record.get("malicious") == Some(&Raw::Bool(true)),
            severity,
            kev,
            record,
            affected,
        })
    }
}

/// What the file says about one package version.
pub(super) fn about(vulnerabilities: &[Vulnerability], package: &Package) -> Facts {
    let mut facts = Facts::default();
    for one in vulnerabilities {
        if !one.affected.iter().any(|affected| affected.covers(package)) {
            continue;
        }
        facts.ids.push(one.id.clone());
        facts.kev |= one.kev;
        facts.malicious |= one.malicious;
        facts.severity = facts.severity.max(one.severity);
    }
    facts
}
