pub const COMPONENT: &str = "gcp";
use tenka_sim_core::setting::Setting;

/// The one project of this process, its number and its owner.
pub static PROJECT: Setting = Setting::new("tenkacloud-local");
pub static NUMBER: Setting = Setting::new("100000000001");
pub static OWNER: Setting = Setting::new("simulator-admin");

/// Whether a name is the ID or the number of the project.
fn is_ours(project: &str) -> bool {
    project == PROJECT || project == NUMBER
}

/// Its callers need the same condition. The simulator turns it on for them.
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub mod appengine;
pub mod batch;
pub mod bigquery;
pub mod bigtable;
pub mod catalog;
pub mod cloudfunctions;
pub mod cloudscheduler;
pub mod cloudsql;
pub mod cloudtasks;
pub mod dataflow;
pub mod dataplane;
pub mod datastudio;
pub mod dns;
pub mod earthengine;
pub mod errorreporting;
pub mod eventarc;
pub mod firebasestorage;
pub mod front;
pub mod jobs;
#[cfg(not(target_family = "wasm"))]
pub mod kms;
pub mod licensemanager;
pub mod material;
pub mod mediacdn;
pub mod message;
pub mod moment;
#[cfg(not(target_family = "wasm"))]
pub mod privateca;
pub mod profiler;
pub mod protowire;
pub mod pubsub;
pub mod regional;
pub mod rest;
pub mod retention;
#[path = "cloudscheduler/locations.rs"]
pub mod scheduler_locations;
pub mod schema;
pub mod sealed;
pub mod secretmanager;
pub mod storage;
pub mod telcoautomation;
pub mod text;
pub mod trace;
#[cfg(not(target_family = "wasm"))]
pub mod universalledger;
pub mod workflows;
