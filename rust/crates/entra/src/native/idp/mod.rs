//! A disposable SAML identity provider on this computer for synthetic users.
//! It depends neither on another cloud provider nor on a login of the host.
mod address;
mod answer;
mod certificate;
mod document;
mod fixture;
mod forms;
mod member;
mod message;
mod moment;
mod page;
mod redirect;
mod request;
mod secret;
mod service_provider;
mod sign_in;
mod sign_out;
mod tenant;
mod web;
mod xml;

use super::{Applications, DirectoryAccess};
pub use address::LocalReply;
pub use fixture::Fixture;
pub use member::Member;
pub use service_provider::ServiceProvider;
use std::{sync::Arc, time::Duration};
pub use tenant::Tenant;

/// The longest run of an interactive fixture. Requests, assertions and
/// sign-out sessions keep their own, much shorter periods.
pub const INTERACTIVE_LIFETIME: Duration = Duration::from_secs(8 * 60 * 60);
/// The longest time between a signed request and the sign-in that answers it.
pub const AUTHN_REQUEST_LIFETIME: Duration = Duration::from_secs(2 * 60);
/// The optional display name for the profile scope.
pub const NAME_CLAIM: &str = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name";
/// What a relying party maps to its email field. It is not the NameID and says
/// nothing about a mailbox.
pub const EMAIL_CLAIM: &str = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress";
pub const OBJECT_CLAIM: &str = "http://schemas.microsoft.com/identity/claims/objectidentifier";
pub const TENANT_CLAIM: &str = "http://schemas.microsoft.com/identity/claims/tenantid";

/// Stores the current login code where only the owner can read it, and tells
/// whether that worked.
pub type Publish = Box<dyn Fn(&str) -> bool + Send + Sync>;

pub struct Config {
    pub access: Option<Arc<dyn DirectoryAccess>>,
    /// Adds a synthetic display name to the signed assertion.
    pub include_name: bool,
    pub origin: String,
    pub service_provider: ServiceProvider,
}

#[derive(Clone, Debug, Default)]
pub struct InteractiveOptions {
    /// Only the target of a link back to the application.
    pub application_origin: String,
    pub parallel_sign_ins: bool,
}

/// Whom a prepared fixture signs in.
pub enum Subject {
    New,
    /// The user of a local directory, so that a person has one address in
    /// every application. The fixture keeps its own issuer and signing key.
    User {
        tenant: String,
        user: String,
    },
    Directory(Arc<dyn DirectoryAccess>),
}

/// What the relying party may know. It holds no credential.
#[derive(Clone, Debug)]
pub struct Publication {
    pub tenant_id: String,
    pub object_id: String,
    pub email: String,
    pub issuer: String,
    pub metadata_url: String,
    pub sso_url: String,
    pub signing_certificate_der: Vec<u8>,
    pub logout_url: String,
}

pub struct TenantConfig {
    pub applications: Arc<dyn Applications>,
    pub origin: String,
    pub local_replies: Vec<LocalReply>,
    /// The end of the run in seconds since 1970.
    pub until: i64,
    pub publish: Publish,
    /// Where `publish` stores the code, for the sign-in form.
    pub code_file: String,
}

#[derive(Clone, Debug)]
pub struct TenantPublication {
    pub tenant_id: String,
    pub object_id: String,
    pub email: String,
    pub issuer: String,
    pub sign_in_url: String,
    pub metadata_url: String,
}

#[cfg(test)]
mod tests;
