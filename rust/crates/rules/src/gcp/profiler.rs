//! Cloud Profiler v2 online session decisions (internal/gcp/profiler).
use alloc::collections::BTreeMap;
use alloc::string::String;

pub struct Deployment<'a> {
    pub project: &'a str,
    pub target: &'a str,
    pub labels: &'a BTreeMap<String, String>,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(&'static str),
    Denied,
    Aborted { retry_ms: i64 },
}

fn alphanumeric(b: u8) -> bool {
    b.is_ascii_lowercase() || b.is_ascii_digit()
}

fn valid_name(name: &str, max: usize, punctuation: &[u8]) -> bool {
    let bytes = name.as_bytes();
    (1..=max).contains(&bytes.len())
        && alphanumeric(bytes[0])
        && alphanumeric(bytes[bytes.len() - 1])
        && name
            .bytes()
            .all(|b| alphanumeric(b) || punctuation.contains(&b))
}

pub fn check_labels(labels: &BTreeMap<String, String>) -> Result<(), Error> {
    let mut total = 0;
    for (name, value) in labels {
        total += name.len() + value.len();
        if !valid_name(name, 63, b"-") || value.len() > 512 || total > 1024 {
            return Err(Error::Invalid(
                "Label names have 1 to 63 lowercase letters, digits or hyphens. A value has at most 512 bytes, all names and values together 1024.",
            ));
        }
    }
    Ok(())
}

pub fn admit(deployment: Option<&Deployment<'_>>, project: &str) -> Result<(), Error> {
    let d = deployment.filter(|d| {
        d.project.len() >= 6
            && d.project.as_bytes()[0].is_ascii_lowercase()
            && valid_name(d.project, 63, b"-:.")
            && valid_name(d.target, 255, b"-_.")
    }).ok_or(Error::Invalid("The deployment needs a projectId and a target of 1 to 255 lowercase letters, digits, hyphens, underscores or periods."))?;
    check_labels(d.labels)?;
    if d.project != project {
        return Err(Error::Denied);
    }
    Ok(())
}

#[derive(Debug, PartialEq, Eq, Clone, Copy)]
pub struct Session<'a> {
    pub profile_type: &'a str,
    pub duration_seconds: u8,
}

fn duration_seconds(profile_type: &str) -> Result<u8, Error> {
    match profile_type {
        "CPU" | "WALL" | "CONTENTION" | "PEAK_HEAP" | "HEAP_ALLOC" => Ok(10),
        "HEAP" | "THREADS" => Ok(0),
        _ => Err(Error::Invalid("Unknown profile type.")),
    }
}

pub struct Request<'a>(&'a [&'a str]);

impl<'a> Request<'a> {
    pub fn create(
        types: &'a [&'a str],
        deployment: Option<&Deployment<'_>>,
        project: &str,
    ) -> Result<Self, Error> {
        if !(1..=7).contains(&types.len()) {
            return Err(Error::Invalid("Name between one and seven profile types."));
        }
        for t in types {
            duration_seconds(t)?;
        }
        admit(deployment, project)?;
        Ok(Self(types))
    }

    /// Supply max(created) per online type for this project and deployment
    /// after expiry in the write transaction. Ties keep request order.
    pub fn next_session(
        &self,
        now_ms: i64,
        latest: &BTreeMap<&str, i64>,
    ) -> Result<Session<'a>, Error> {
        let mut oldest = now_ms.saturating_add(1);
        let mut chosen = "";
        for &t in self.0 {
            let last = latest.get(t).copied().unwrap_or(0);
            if last < oldest {
                chosen = t;
                oldest = last;
            }
        }
        // Go rounds the remaining delay up to a millisecond. Creation
        // timestamps already have millisecond precision, so floor now.
        let retry_ms = oldest.saturating_sub(now_ms).saturating_add(60_000);
        if retry_ms > 0 {
            return Err(Error::Aborted { retry_ms });
        }
        Ok(Session {
            profile_type: chosen,
            duration_seconds: duration_seconds(chosen)?,
        })
    }
}
