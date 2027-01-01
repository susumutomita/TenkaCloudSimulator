pub const COMPONENT: &str = "hybrid";

#[cfg(not(target_family = "wasm"))]
pub mod browser;
#[cfg(not(target_family = "wasm"))]
pub mod builds;
#[cfg(not(target_family = "wasm"))]
pub mod channel;
#[cfg(not(target_family = "wasm"))]
pub mod clock;
#[cfg(not(target_family = "wasm"))]
pub mod emulator;
#[cfg(not(target_family = "wasm"))]
pub mod failure;
#[cfg(not(target_family = "wasm"))]
pub mod form;
#[cfg(not(target_family = "wasm"))]
pub mod forward;
#[cfg(not(target_family = "wasm"))]
pub mod functions;
#[cfg(not(target_family = "wasm"))]
pub mod gate;
#[cfg(not(target_family = "wasm"))]
pub mod grants;
#[cfg(not(target_family = "wasm"))]
pub mod pipelines;
#[cfg(not(target_family = "wasm"))]
pub mod ports;
#[cfg(not(target_family = "wasm"))]
pub mod prepare;
#[cfg(not(target_family = "wasm"))]
pub mod progress;
#[cfg(not(target_family = "wasm"))]
pub mod provision;
#[cfg(not(target_family = "wasm"))]
pub mod public_layers;
#[cfg(not(target_family = "wasm"))]
pub mod registry;
#[cfg(not(target_family = "wasm"))]
pub mod resources;
#[cfg(not(target_family = "wasm"))]
pub mod roles;
#[cfg(not(target_family = "wasm"))]
pub mod routes;
#[cfg(not(target_family = "wasm"))]
pub mod serve;
#[cfg(not(target_family = "wasm"))]
pub mod sign;
#[cfg(not(target_family = "wasm"))]
pub mod signin;
#[cfg(not(target_family = "wasm"))]
pub mod stacks;
#[cfg(not(target_family = "wasm"))]
pub mod start;
#[cfg(not(target_family = "wasm"))]
pub mod support;
mod universe;
#[cfg(not(target_family = "wasm"))]
pub mod zones;
use std::{
    collections::BTreeSet,
    io::{self, Write},
};
use tenka_sim_rules::delegation::{Rule, owner};
use universe::{BROWSER, DEFAULT, NAMESPACES, OPERATIONS, SERVICES};

#[cfg(not(target_family = "wasm"))]
/// Writes a line for the operator.
pub fn say(line: std::fmt::Arguments<'_>) {
    // A lost reader of the log must not end the work.
    let _ = writeln!(io::stderr(), "{line}");
}

#[cfg(not(target_family = "wasm"))]
pub type Input = http::Request<Vec<u8>>;
#[cfg(not(target_family = "wasm"))]
pub type Reply = http::Response<Vec<u8>>;

/// Only for the two bundled policies. A forbid takes precedence, and
/// ambiguous or missing owners stop startup.
pub fn write_default(mut out: impl Write, browser: bool) -> io::Result<()> {
    let rules: Vec<_> = DEFAULT
        .iter()
        .chain(if browser { BROWSER } else { &[] })
        .collect();
    let mut write = |action: &str, resource: &str| -> io::Result<()> {
        let owner = owner(&rules, action, resource).map_err(io::Error::other)?;
        writeln!(out, "{action:<10} {resource:<34} {owner}")
    };
    write("serve", "*")?;
    for service in SERVICES {
        write("serve", service)?;
        for op in OPERATIONS
            .iter()
            .filter(|op| op.split_once(':').is_some_and(|(name, _)| name == *service))
        {
            write("serve", op)?;
        }
    }
    write("provision", "*")?;
    for namespace in NAMESPACES {
        write("provision", &format!("{namespace}::*"))?
    }
    for action in ["provision", "expose"] {
        let names: BTreeSet<_> = rules
            .iter()
            .filter(|rule| rule.2 == action && rule.3 != "*")
            .map(|rule| rule.3)
            .collect();
        for name in names {
            write(action, name)?;
        }
    }
    Ok(())
}
