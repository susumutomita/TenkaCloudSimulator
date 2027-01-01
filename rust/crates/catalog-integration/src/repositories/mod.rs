//! The repositories behind the connections whose handshake the operator of
//! this process completed. AWS CodePipeline reads them here, and AWS CodeBuild
//! clones them with the same reader through a port of its own.
#[cfg(not(target_family = "wasm"))]
pub mod git;

use std::collections::BTreeMap;
use time::OffsetDateTime;

pub struct Commit {
    pub authored: OffsetDateTime,
    pub message: String,
    /// A ZIP archive of its files, if one was asked for.
    pub archive: Vec<u8>,
}

/// Why a repository was not read.
#[derive(Debug)]
pub enum Unread {
    /// The repository, or its address, has no success to give. The caller
    /// learns this reason.
    Refused(String),
    /// This process could not do its part. Only the log has the reason.
    Failed(String),
}
pub type Result<T> = std::result::Result<T, Unread>;

/// A connection is named by its ConnectionName. Each call can take minutes, so
/// the caller holds no lock on the state meanwhile.
pub trait Repositories: Send + Sync {
    fn connected(&self, connection: &str, provider: &str) -> bool;
    /// The commits of the branches and tags by their full names.
    fn refs(&self, connection: &str, repository: &str) -> Result<BTreeMap<String, String>>;
    fn commit(
        &self,
        connection: &str,
        repository: &str,
        commit: &str,
        archive: bool,
    ) -> Result<Commit>;
    /// End the reads that go on. Their actions continue with the next start.
    fn stop(&self);
}
