//! A disposable SAML identity provider on this computer for synthetic users.
//! It depends neither on another cloud provider nor on a login of the host.
#![expect(dead_code, reason = "the tenant will use the rest")]
mod address;
mod answer;
mod certificate;
mod document;
mod fixture;
mod moment;
mod page;
mod redirect;
mod request;
mod secret;
mod service_provider;
mod sign_in;
mod sign_out;
mod web;
mod xml;

use super::{Applications, DirectoryAccess, Host, Reply, Request};
pub use address::LocalReply;
pub use fixture::Fixture;
use serde::Serialize;
pub use service_provider::ServiceProvider;
use std::{sync::Arc, time::Duration};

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

/// The user of a directory as a program knows them that signs in like a
/// person: with the address, the password and an authenticator app.
#[derive(Clone, Serialize)]
pub struct Member {
    pub email: String,
    pub password: String,
    /// Base32 of RFC 4648 without padding.
    #[serde(rename = "totpSecret")]
    pub totp_secret: String,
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

pub struct Tenant(Member, TenantPublication);

impl Tenant {
    pub fn new(_config: TenantConfig, _host: Host) -> Result<Self, String> {
        Err("the identity provider is not available yet".into())
    }
    pub fn member(&self) -> Member {
        self.0.clone()
    }
    pub fn public(&self) -> TenantPublication {
        self.1.clone()
    }
    pub fn handles(&self, _path: &str) -> bool {
        false
    }
    pub fn handle(&self, _request: &Request) -> Reply {
        Reply::default()
    }
    pub fn close(&self) {}
}
