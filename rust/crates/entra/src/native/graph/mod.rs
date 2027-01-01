//! The Microsoft Graph subset of one disposable directory. Its management
//! authority and its access tokens are valid only here.
use super::{
    Application, Applications, Certified, DirectoryAccess, Host, Reply, Request, claims::Mapping,
    signing::Unavailable,
};
use std::sync::Arc;

pub const APPLICATION_READ_ALL: &str = "9a5d68dd-52b0-4cc2-bd40-abcf44ac3a30";
pub const APPLICATION_READ_WRITE_ALL: &str = "1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9";
pub const APP_ROLE_ASSIGNMENT_READ_WRITE_ALL: &str = "06b708a9-e830-4db3-a914-8e69da51d44f";
pub const GROUP_READ_WRITE_ALL: &str = "62a82d76-70ea-41e2-9197-370581804d09";
pub const ORGANIZATION_READ_ALL: &str = "498476ce-e0fe-48b0-b801-37ba7e2685c6";
pub const POLICY_READ_ALL: &str = "246dd0d5-5bd0-4def-940b-0421030a5b68";
pub const POLICY_READ_WRITE_APPLICATION_CONFIGURATION: &str =
    "be74164b-cff1-491c-8741-e671cb536e13";
pub const USER_INVITE_ALL: &str = "09850681-111b-4a89-9bed-3f2cae46d706";
pub const USER_READ_ALL: &str = "df021288-bdef-4463-88db-98f22de89214";

/// Resolves the explicit permission that the operator asks for. There is no
/// default permission.
pub fn application_role_id(permission: &str) -> Option<&'static str> {
    match permission {
        "Application.Read.All" => Some(APPLICATION_READ_ALL),
        "Application.ReadWrite.All" => Some(APPLICATION_READ_WRITE_ALL),
        _ => None,
    }
}

const UNAVAILABLE: &str = "the directory is not available yet";

/// One directory behind one TLS listener.
pub struct Directory {
    tenant: String,
    graph: String,
    user: String,
}

impl Directory {
    /// A new directory and the token of its operator.
    pub fn new(_host: Host) -> Result<(Arc<Self>, String), String> {
        Err(UNAVAILABLE.into())
    }
    /// Keeps template registrations and the synthetic subject in a dedicated
    /// database. A new owner retires the previous one.
    pub fn open(_db: rusqlite::Connection, _host: Host) -> Result<(Arc<Self>, String), String> {
        Err(UNAVAILABLE.into())
    }
    pub fn tenant_id(&self) -> &str {
        &self.tenant
    }
    /// The object ID of the service principal of Graph itself.
    pub fn graph_id(&self) -> &str {
        &self.graph
    }
    /// The tenant and its synthetic user.
    pub fn subject(&self) -> (String, String) {
        (self.tenant.clone(), self.user.clone())
    }
    pub fn handle(&self, _request: &Request) -> Reply {
        let mut reply = Reply::new(Vec::new());
        *reply.status_mut() = http::StatusCode::SERVICE_UNAVAILABLE;
        reply
    }
    /// Lets an application use a permission that its registration did not ask
    /// for, and calls `report` with the names of both.
    pub fn consent_to(&self, _report: Box<dyn Fn(&str, &str) + Send + Sync>) {}
    /// Binds the identity provider to one enterprise application, named by its
    /// service principal.
    pub fn bind_saml(self: &Arc<Self>, _principal: &str) -> Result<SamlAccess, String> {
        Err(UNAVAILABLE.into())
    }
}

/// A read-only decision of the directory for one identity provider.
#[derive(Clone)]
pub struct SamlAccess {
    directory: Arc<Directory>,
}

impl DirectoryAccess for SamlAccess {
    fn subject(&self) -> (String, String) {
        self.directory.subject()
    }
    fn assertion_mapping(&self, _tenant: &str, _user: &str) -> Option<Mapping> {
        None
    }
    fn signing_certificate(&self) -> Result<Certified, Unavailable> {
        Err(Unavailable::Authority)
    }
}

/// Every enterprise application of a directory.
pub struct Enterprise(pub Arc<Directory>);

impl Applications for Enterprise {
    fn subject(&self) -> (String, String) {
        self.0.subject()
    }
    fn by_client(&self, _app_id: &str) -> Option<Application> {
        None
    }
    fn by_identifier(&self, _entity_id: &str) -> Option<Application> {
        None
    }
}
