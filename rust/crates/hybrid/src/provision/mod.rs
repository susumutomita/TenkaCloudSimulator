//! Prepares a CloudFormation template for an emulator that cannot create some of its
//! resources yet. The emulator still creates every resource it understands. The
//! module holds no network or storage code.
mod adapt;
mod api_method;
mod api_resource;
mod build_project;
mod constant;
mod custom;
pub mod deployment;
mod document;
mod error;
mod foreign;
mod function_image;
mod gateway_responses;
mod gateway_stages;
mod idle_layer;
pub(crate) mod json;
mod layers;
mod method_responses;
mod python;
mod reads;
mod record_name;
mod render;
mod seal;
mod senders;
mod state_machine;
mod subject;
mod succeed;
mod table_index;
mod tags;
mod template;
#[cfg(test)]
mod tests;
mod types;
mod value;
mod values;
mod web_acl;
pub mod yaml;
pub(crate) mod zip;

pub use api_method::{
    IntegrationResponse, METHOD_RESPONSE_LIMIT, Method, MethodIntegration, MethodResponse,
    is_method_status, parse_method,
};
pub use document::document;
pub use error::{Error, Fault, Result, Word, new_fault, status_fault};
pub use function_image::{
    IMAGE_HOST, ImageConfig, ImageFunction, ImagePin, parse_stand_in, stand_in_code,
};
pub use gateway_responses::{
    GatewayResponses, MethodResponses, ResponseLists, StageDeployment, parse_method_responses,
};
pub use layers::{EGRESS_LAYER, NODE_LAYER, compat_layer};
pub use python::portable_layer;
pub use seal::{asks_tenka, original, request_seal, sealed};
pub use state_machine::{BUILD_HEARTBEAT, BuildRequest};
pub use subject::{Subject, UNKNOWN_SERVICE};
pub use tags::Tags;
pub use template::{Replacements, Template, parse, prepared, template_size};
pub use types::{
    DEPLOYMENT_TYPE, DOMAIN_SUFFIX, DOMAIN_TYPE, FUNCTION_URL_TYPE, METHOD_RESPONSES_SUFFIX,
    METHOD_RESPONSES_TYPE, METHOD_TYPE, MFA_SUFFIX, MFA_TYPE, NOTIFICATION_RULE_TYPE, PATH_TYPE,
    PIPELINE_TYPE, TABLE_INDEXES_SUFFIX, TABLE_INDEXES_TYPE, TAGS_SUFFIX, TAGS_TYPE, TARGET_TYPE,
    TYPES, WAF_ID_SUFFIX, WAF_ID_TYPE, WEB_ACL_LOGGING_TYPE, WEB_ACL_SETTINGS_SUFFIX,
    WEB_ACL_SETTINGS_TYPE,
};
pub use values::Values;
pub use web_acl::RuleVersion;
pub use zip::is_archive;
