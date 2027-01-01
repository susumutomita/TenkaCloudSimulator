pub const COMPONENT: &str = "gcp";
pub mod alloydb;
pub mod appengine;
#[path = "appengine/locations.rs"]
pub mod appengine_locations;
pub mod bigquery;
pub mod catalog;
pub mod cloudfunctions;
pub mod cloudscheduler;
pub mod cloudsql;
pub mod cloudtasks;
pub mod dataflow;
pub mod material;
mod page;
pub mod protowire;
pub mod pubsub;
pub mod rest;
pub mod retention;
#[path = "cloudscheduler/locations.rs"]
pub mod scheduler_locations;
pub mod schema;
pub mod storage;
pub mod telcoautomation;
pub mod workflows;
