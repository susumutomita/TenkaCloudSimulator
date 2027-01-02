/// Compiled components. This does not advertise any implemented service operations.
pub const COMPONENTS: &[&str] = &[
    #[cfg(has_aws)]
    tenka_sim_aws::COMPONENT,
    #[cfg(feature = "aws")]
    tenka_sim_cognito::COMPONENT,
    #[cfg(has_catalog)]
    tenka_sim_aws_catalog::COMPONENT,
    #[cfg(has_gcp)]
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
/// The reader of the repositories behind AWS CodeConnections.
#[cfg(all(feature = "aws", not(target_family = "wasm")))]
pub mod repositories {
    pub use tenka_sim_catalog_integration::repositories::git::{Git, Provider};
}
/// The tags that CloudFormation itself gives to a pipeline, as a part of its request.
#[cfg(all(feature = "aws", not(target_family = "wasm")))]
pub use tenka_sim_catalog_integration::codepipeline::StackTags;
pub use tenka_sim_core::{clock, id, policy, store};

mod access;
#[cfg(has_catalog)]
mod catalog;
#[cfg(has_catalog)]
pub use catalog::owns as catalog_selected;
/// The sources, the logs and the isolated worker of AWS CodeBuild.
#[cfg(all(feature = "aws", not(target_family = "wasm")))]
pub mod builds {
    pub use crate::ingress::builds::Options;
    /// Whether the AWS Emulator has to own the service of an action of a build.
    pub fn external_action(action: &str) -> bool {
        tenka_sim_aws::worker::Operation::external_action(action)
    }
    #[cfg(unix)]
    pub use crate::ingress::builds::Worker;
}
#[cfg(feature = "aws")]
mod inference;
#[cfg(all(
    feature = "aws",
    feature = "containers",
    feature = "python",
    not(target_family = "wasm")
))]
pub use catalog::program as container_program;
#[cfg(all(feature = "aws", feature = "containers", not(target_family = "wasm")))]
pub use catalog::worker as container_worker;
#[cfg(has_catalog)]
pub use catalog::{body_limit as catalog_body_limit, control_limit};
#[cfg(all(feature = "aws", feature = "containers", not(target_family = "wasm")))]
pub use ingress::containers;
#[cfg(feature = "aws")]
pub use ingress::images;
#[cfg(feature = "aws")]
pub use ingress::ports::docdb;
#[cfg(feature = "aws")]
pub use ingress::ports::keyspaces;
#[cfg(feature = "aws")]
pub use ingress::ports::redis;
#[cfg(feature = "aws")]
pub use ingress::ports::{PortIdentity, Signature as PortSignature};
/// The MQTT connections of AWS IoT, whose bytes the server moves.
#[cfg(feature = "aws")]
pub mod mqtt {
    pub use crate::ingress::mqtt::{Line, Opened};
    pub use tenka_sim_catalog_network::mqtt::*;
}
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::docdb as catalog_docdb;
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::handover::check_handed_over;
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::ports as catalog_ports;
#[cfg(feature = "aws")]
pub use tenka_sim_aws_catalog::redis as catalog_redis;
mod ingress;
#[cfg(has_machines)]
pub mod vm;
#[cfg(feature = "sakura")]
pub use tenka_sim_sakura::directory::literal_query as sakura_directory_query;
pub mod schema;
pub use ingress::Simulator;
#[cfg(not(target_family = "wasm"))]
mod native;
pub use access::Principal;
#[cfg(not(target_family = "wasm"))]
pub use native::NativeHost;
#[cfg(all(feature = "vm", unix))]
pub use tenka_sim_guest::battle;

/// The use beside the official AWS Emulator.
#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
pub use ingress::delegation;
#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
pub use tenka_sim_catalog_integration::codepipeline::events as pipeline_events;
#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
pub use tenka_sim_hybrid as hybrid;
#[cfg(feature = "official-aws")]
pub use tenka_sim_hybrid::write_default as write_default_delegation;

pub mod registry;

pub mod cloudshell;
#[cfg(has_aws)]
mod identity;
pub mod management;

/// Catalog sectors linked by the umbrella build. Linking a sector does not
/// itself advertise any operation or install an HTTP handler.
#[cfg(feature = "aws")]
pub const CATALOG_SECTORS: &[&str] = &[
    tenka_sim_catalog_business::SECTOR,
    tenka_sim_catalog_compute::SECTOR,
    tenka_sim_catalog_data::SECTOR,
    tenka_sim_catalog_integration::SECTOR,
    tenka_sim_catalog_management::SECTOR,
    tenka_sim_catalog_media::SECTOR,
    tenka_sim_catalog_ml::SECTOR,
    tenka_sim_catalog_network::SECTOR,
    tenka_sim_catalog_security::SECTOR,
];

#[cfg(feature = "aws-bedrock-runtime")]
pub use tenka_sim_aws::bedrock_runtime::{Inference, selected as bedrock_runtime_selected};
#[cfg(feature = "aws-claude-platform")]
pub use tenka_sim_aws::claudeplatform::body_limit as claude_platform_limit;
#[cfg(feature = "aws-route53")]
pub use tenka_sim_aws::route53::selected as route53_selected;

#[cfg(all(feature = "aws", not(target_family = "wasm")))]
pub use tenka_sim_aws::{cfn::stack_user_data, ec2::repair};
