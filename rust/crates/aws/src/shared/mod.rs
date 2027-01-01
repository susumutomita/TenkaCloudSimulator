//! AWS request identity and transport shared across services.
use http::Request;
use tenka_sim_core::policy::Policy;
use tenka_sim_rules::handoff::Scope;

pub(crate) mod audit;
pub mod deliver;
pub(crate) mod query;
pub mod schema;
pub mod sdk;
pub(crate) mod unique;
pub use unique::members;
pub(crate) mod wire;
pub mod worker;

#[derive(Clone, Copy)]
pub enum Principal<'a> {
    Local(&'a str),
    Live(&'a crate::sdk::Session, Option<&'a Scope>),
    Role {
        policy: &'a Policy,
        user_id: &'a str,
        scope: Option<&'a Scope>,
    },
}

pub(crate) fn header<'a>(req: &'a Request<Vec<u8>>, name: &str) -> &'a str {
    req.headers().get(name).map_or("", |v| {
        std::str::from_utf8(v.as_bytes()).unwrap_or("\u{fffd}")
    })
}
