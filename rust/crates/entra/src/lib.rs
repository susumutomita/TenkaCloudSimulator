//! A disposable synthetic Microsoft Entra directory for local tests: its Graph
//! API, its SAML identity provider and an OpenID Connect verification fixture.
//! Nothing here reaches Microsoft, and no identity exists outside of a run.
pub const COMPONENT: &str = "entra";

#[cfg(not(target_family = "wasm"))]
mod native;
#[cfg(not(target_family = "wasm"))]
pub use native::*;
