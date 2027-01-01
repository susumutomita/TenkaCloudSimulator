//! Provider names and the single literal routing boundary.

pub const PREFIX: &str = "/_simulator/providers/";

/// The greatest body that one of the services below takes: a Pub/Sub
/// publish of 10 MiB in Base64.
pub const PROVIDER_LIMIT: usize = 14 << 20;

/// These services check the size of a body themselves. The server must not cut
/// it shorter before.
pub fn bounds_itself(path: &str) -> bool {
    path.strip_prefix(PREFIX).is_some_and(|rest| {
        let name = rest.split('/').next().unwrap_or_default();
        matches!(name, "gcp" | "azure" | "vmware-cloud") || name.starts_with("azure-")
    })
}

/// The data planes of Azure refuse a body without hanging up, as long as little
/// of it is left to read.
pub fn keeps_connection(path: &str, body: usize) -> bool {
    path.strip_prefix(PREFIX).is_some_and(|rest| {
        let name = rest.split('/').next().unwrap_or_default();
        name.starts_with("azure") && name != "azure-arm"
    }) && body < 256 << 10
}

/// Routing names only, including the pinned Google discovery catalog.
/// Keep unknown paths distinct from known, unbundled APIs. This list
/// grants no permissions and never contributes to capabilities.
pub fn google_service(path: &str) -> Option<&'static str> {
    if path.starts_with("/upload/storage/v1/")
        || path.starts_with("/download/storage/v1/")
        || path == "/batch/storage/v1"
    {
        return Some("storage");
    }
    let name = path.strip_prefix('/')?.split('/').next()?;
    const NAMES: &[&str] = &[
        "alloydb",
        "apigateway",
        "appengine",
        "artifactregistry",
        "backupdr",
        "batch",
        "biglake",
        "bigquery",
        "bigtable",
        "bigtableadmin",
        "blockchainnodeengine",
        "cloudbuild",
        "clouddeploy",
        "clouderrorreporting",
        "cloudfunctions",
        "cloudkms",
        "cloudlocationfinder",
        "cloudprofiler",
        "cloudscheduler",
        "cloudtasks",
        "cloudtrace",
        "composer",
        "compute",
        "dataflow",
        "dataform",
        "datafusion",
        "dataplex",
        "dataproc",
        "datastream",
        "datastudio",
        "developerconnect",
        "dns",
        "earthengine",
        "eventarc",
        "file",
        "firebaseapphosting",
        "firebaserules",
        "firebasestorage",
        "firestore",
        "gkebackup",
        "hypercomputecluster",
        "ids",
        "licensemanager",
        "logging",
        "looker",
        "lustre",
        "managedkafka",
        "memcache",
        "metastore",
        "monitoring",
        "netapp",
        "networkconnectivity",
        "networkmanagement",
        "networksecurity",
        "networkservices",
        "osconfig",
        "parametermanager",
        "privateca",
        "pubsub",
        "redis",
        "secretmanager",
        "securesourcemanager",
        "servicedirectory",
        "spanner",
        "sqladmin",
        "storage",
        "telcoautomation",
        "universalledger",
        "vmwareengine",
        "workflowexecutions",
        "workflows",
        "workloadmanager",
        "workstations",
    ];
    NAMES.iter().copied().find(|n| *n == name)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RegistrationError {
    Invalid,
    Duplicate,
}

fn valid_name(name: &str) -> bool {
    let Some((first, rest)) = name.as_bytes().split_first() else {
        return false;
    };
    first.is_ascii_lowercase()
        && rest.len() <= 31
        && rest
            .iter()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == b'-')
}

pub fn registration(name: &str, exists: bool) -> Result<(), RegistrationError> {
    if !valid_name(name) {
        return Err(RegistrationError::Invalid);
    }
    if exists {
        return Err(RegistrationError::Duplicate);
    }
    Ok(())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Route<'a> {
    Default,
    Provider {
        name: &'a str,
        escaped_tail: &'a str,
        decoded_tail: &'a [u8],
    },
    Reject,
}

/// The prefix is recognized on the decoded path. Its spelling and the entire
/// provider segment must also be literal in the escaped path.
pub fn route<'a>(escaped: &'a str, decoded: &'a [u8]) -> Route<'a> {
    let Some(rest) = decoded.strip_prefix(PREFIX.as_bytes()) else {
        return Route::Default;
    };
    let Some(raw) = escaped.strip_prefix(PREFIX) else {
        return Route::Reject;
    };
    let (name, escaped_tail) = raw.split_at(raw.find('/').unwrap_or(raw.len()));
    if !valid_name(name) {
        return Route::Reject;
    }
    let Some(decoded_tail) = rest.strip_prefix(name.as_bytes()) else {
        return Route::Reject;
    };
    if escaped_tail.is_empty() && decoded_tail.is_empty() {
        return Route::Provider {
            name,
            escaped_tail: "/",
            decoded_tail: b"/",
        };
    }
    if escaped_tail.is_empty() || !decoded_tail.starts_with(b"/") {
        return Route::Reject;
    }
    Route::Provider {
        name,
        escaped_tail,
        decoded_tail,
    }
}
