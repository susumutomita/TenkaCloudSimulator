//! CodeCatalyst routing for the authenticated local operator.
use serde_json::{Value, json};
use tenka_sim_rules::aws::codecatalyst as rules;
mod store;
pub use store::{Actor, Error, fixture, http_api};
pub fn matches(request: &http::Request<Vec<u8>>) -> bool {
    let headers = request.headers();
    let path = request.uri().path();
    headers
        .get_all("x-simulator-service")
        .iter()
        .any(|v| v == "codecatalyst")
        || headers
            .get("authorization")
            .and_then(|h| h.to_str().ok())
            .is_some_and(|v| {
                (v.starts_with("Bearer ")
                    && (path == "/v1/spaces" || path.starts_with("/v1/spaces/")))
                    || v.split_once("Credential=")
                        .and_then(|(_, scope)| scope.split('/').nth(3))
                        == Some("codecatalyst")
            })
}

pub fn capabilities() -> Value {
    json!({"operations":["ListSpaces","GetSpace","UpdateSpace","DeleteSpace",
        "ListProjects","CreateProject","GetProject","UpdateProject","DeleteProject",
        "ListWorkflows","GetWorkflow"], "protocol":"REST-JSON","scope":"team",
        "console":false,"reference":"/_simulator/docs/codecatalyst.html","workflowExecution":false,"authorization":"local operator"})
}
