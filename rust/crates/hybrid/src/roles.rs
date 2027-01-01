//! What the roles and the services of the emulator may do with this simulator. The
//! emulator owns the roles, so it decides, and Tenka asks it.
mod context;
pub mod grants;
mod policies;
mod policy;
pub mod read;

pub use policies::RolePolicies;
