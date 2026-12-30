/// Compiled components. This does not advertise any implemented service operations.
pub const COMPONENTS: &[&str] = &[
    #[cfg(feature = "aws-ssm")]
    tenka_sim_aws::COMPONENT,
    #[cfg(feature = "aws")]
    tenka_sim_cognito::COMPONENT,
    #[cfg(feature = "aws")]
    tenka_sim_aws_catalog::COMPONENT,
    #[cfg(feature = "gcp")]
    tenka_sim_gcp::COMPONENT,
    #[cfg(feature = "azure")]
    tenka_sim_azure::COMPONENT,
    #[cfg(feature = "entra")]
    tenka_sim_entra::COMPONENT,
    #[cfg(feature = "sakura")]
    tenka_sim_sakura::COMPONENT,
    #[cfg(feature = "partners")]
    tenka_sim_partners::COMPONENT,
    #[cfg(feature = "console")]
    tenka_sim_web::COMPONENT,
    #[cfg(feature = "python")]
    tenka_sim_python::COMPONENT,
    #[cfg(feature = "containers")]
    tenka_sim_workload::COMPONENT,
    #[cfg(feature = "vm")]
    tenka_sim_guest::COMPONENT,
    #[cfg(feature = "official-aws")]
    tenka_sim_hybrid::COMPONENT,
];

use http::{Method, Request, Response, StatusCode};
pub use tenka_sim_core::Host;

/// Public health route only. Private routes require the access layer.
pub fn handle_public<B>(request: &Request<B>) -> Response<Vec<u8>> {
    match (request.method(), request.uri().path()) {
        (&Method::GET, "/_simulator/health") => {
            tenka_sim_wire::json(StatusCode::OK, br#"{"status":"ok","simulator":true}"#)
        }
        (_, "/_simulator/health") => {
            let mut response = Response::default();
            *response.status_mut() = StatusCode::METHOD_NOT_ALLOWED;
            response
        }
        _ => tenka_sim_wire::json(
            StatusCode::NOT_IMPLEMENTED,
            br#"{"error":"unsupported route"}"#,
        ),
    }
}

#[cfg(not(target_family = "wasm"))]
pub mod keys {
    #[cfg(feature = "aws")]
    pub use tenka_sim_aws::keys::ssm_key;
    pub use tenka_sim_core::keys::operator_token;
}
pub use tenka_sim_core::{clock, id, policy, store};

mod access;
#[cfg(feature = "aws")]
mod catalog;
#[cfg(feature = "aws")]
pub use catalog::owns as catalog_selected;
#[cfg(all(
    feature = "aws",
    feature = "containers",
    feature = "python",
    not(target_family = "wasm")
))]
pub use catalog::program as container_program;
#[cfg(all(feature = "aws", feature = "containers", not(target_family = "wasm")))]
pub use catalog::worker as container_worker;
#[cfg(feature = "aws")]
pub use ingress::ports::docdb;
#[cfg(feature = "aws")]
pub use ingress::ports::redis;
#[cfg(feature = "aws")]
pub use ingress::ports::{PortIdentity, Signature as PortSignature};
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::docdb as catalog_docdb;
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::handover::check_handed_over;
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::ports as catalog_ports;
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::redis as catalog_redis;
mod ingress;
pub mod schema;
pub use ingress::Simulator;
#[cfg(not(target_family = "wasm"))]
mod native;
pub use access::Principal;
#[cfg(not(target_family = "wasm"))]
pub use native::NativeHost;

#[cfg(feature = "official-aws")]
pub use tenka_sim_hybrid::write_default as write_default_delegation;

pub mod registry;

pub mod cloudshell;
#[cfg(feature = "aws-ssm")]
mod identity;
pub mod management;

#[cfg(all(feature = "aws", not(target_family = "wasm")))]
pub use tenka_sim_aws::{cfn::stack_user_data, ec2::repair};

#[cfg(feature = "aws")]
pub use tenka_sim_aws::route53::selected as route53_selected;
