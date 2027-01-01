//! What the roles and the services of the emulator may do with this simulator. The
//! emulator owns the roles, so it decides, and Tenka asks it.
mod calls;
mod conditions;
mod context;
pub mod grants;
mod owned;
mod policies;
mod policy;
pub mod read;
mod repeat;
mod stand_in;

pub use calls::RoleCalls;
pub use policies::RolePolicies;
pub use stand_in::StandIns;
