//! What the directory, the identity provider and the command that runs them
//! share.
use std::{net::SocketAddr, sync::Arc};

pub mod claims;
pub mod graph;
pub mod idp;
pub mod signing;
pub mod verification;

use claims::Mapping;
use signing::{SigningKey, Unavailable};

pub type Host = Arc<dyn tenka_sim_core::Host + Send + Sync>;
pub type Request = http::Request<Vec<u8>>;
pub type Reply = http::Response<Vec<u8>>;

/// How a request reached the listener. The listener puts it into the extensions
/// of every request. A handler refuses a request without it.
#[derive(Clone, Copy, Debug)]
pub struct Arrival {
    pub peer: SocketAddr,
    pub tls: bool,
    /// The request line named a whole URL instead of a path.
    pub absolute: bool,
}

/// What a directory grants to the identity provider of one service provider.
/// The identity provider gets a scoped signer and gives away no login code.
pub trait DirectoryAccess: Send + Sync {
    /// The tenant and the user.
    fn subject(&self) -> (String, String);
    /// `None` when the user may not sign in now.
    fn assertion_mapping(&self, tenant: &str, user: &str) -> Option<Mapping>;
    fn signing_certificate(&self) -> Result<Certified, Unavailable>;
}

/// A signer with its certificate in DER.
#[derive(Clone)]
pub struct Certified {
    pub signer: Arc<dyn Signer>,
    pub certificate: Vec<u8>,
}

/// A key that can be taken back at any time.
pub trait Signer: Send + Sync {
    /// The public key as a DER SubjectPublicKeyInfo.
    fn public(&self) -> Vec<u8>;
    /// RSASSA-PKCS1-v1_5 with SHA-256 over the message.
    fn sign(&self, message: &[u8]) -> Result<Vec<u8>, Unavailable>;
}

impl Signer for SigningKey {
    fn public(&self) -> Vec<u8> {
        self.public_der()
    }
    fn sign(&self, message: &[u8]) -> Result<Vec<u8>, Unavailable> {
        self.sign_sha256(message)
    }
}

/// Finds the enterprise applications of one directory. Every call reads the
/// current configuration.
pub trait Applications: Send + Sync {
    /// The tenant and the user.
    fn subject(&self) -> (String, String);
    fn by_client(&self, app_id: &str) -> Option<Application>;
    /// Finds the application that has exactly this identifier URI.
    fn by_identifier(&self, entity_id: &str) -> Option<Application>;
}

/// One enterprise application. All members come from the same state of the
/// directory, so that one decision never mixes two configurations.
#[derive(Clone)]
pub struct Application {
    pub app_id: String,
    pub name: String,
    pub reply_urls: Vec<String>,
    /// The user may sign in, with the claims of `mapping`.
    pub assigned: bool,
    /// The attached policy, also without an assignment.
    pub mapping: Mapping,
    /// `None` without a valid selected certificate. The signer can refuse when
    /// the directory changed after the lookup.
    pub signing: Option<Certified>,
}
