//! What the Lambda functions of the emulator need from Tenka while they run: the way
//! to hosts that the emulator does not reach and to the services that Tenka owns.
#![expect(
    clippy::disallowed_methods,
    reason = "a native part with threads, whose certificates are files of the operator"
)]
pub mod client;
mod command;
pub mod containers;
mod crew;
pub mod egress;
pub mod engine;
pub mod entra;
mod environment;
mod events;
mod fault;
mod hosted;
pub mod hosts;
pub mod image_update;
pub mod message;
mod names;
mod outside;
mod pool;
mod prepare;
mod runtime;

use crate::{clock::Ctx, start::Start};
use anyhow::{Error, Result, anyhow};
use client::Https;
use hosts::{Host, Hosts, Target};
use std::{path::Path, sync::Arc};

/// The type whose functions Tenka prepares.
const FUNCTION: &str = "AWS::Lambda::Function";

/// Reads `--aws-lambda-host` and `--aws-lambda-host-ca`, a PEM file that certifies the
/// addresses of this computer.
pub fn select(start: &Start, stated: &[String], authority: &str) -> Result<Hosts> {
    let functions = start.provisions(FUNCTION);
    hosts::admissible(stated, !authority.is_empty(), functions).map_err(Error::msg)?;
    let runtime = start.emulator.runtime();
    let local = (!authority.is_empty())
        .then(|| {
            std::fs::read(Path::new(authority))
                .ok()
                .and_then(|pem| Https::local(runtime.clone(), &pem))
                .ok_or_else(|| {
                    anyhow!("--aws-lambda-host-ca must name a PEM file with a CA certificate")
                })
        })
        .transpose()?
        .map(Arc::new);
    let assigned = hosts::assignments(stated, local.is_some()).map_err(Error::msg)?;
    let direct = Arc::new(Https::direct(runtime.clone()));
    Ok(assigned
        .into_iter()
        .filter_map(|(name, target)| {
            let host = match target {
                Target::Direct => Host {
                    address: name.clone(),
                    way: direct.clone(),
                },
                Target::Public => Host {
                    address: name.clone(),
                    way: Arc::new(Https::public(runtime.clone())),
                },
                Target::Local(address) => Host {
                    address,
                    way: local.clone()?,
                },
            };
            Some((name, host))
        })
        .collect())
}

/// Leads the names that the operator did not assign to another way, such as those of
/// Microsoft Entra ID to the local Entra.
pub fn lead(hosts: &mut Hosts, names: &[&str], way: &Arc<dyn hosts::Way>) {
    for name in names {
        hosts.entry((*name).into()).or_insert_with(|| Host {
            address: (*name).into(),
            way: way.clone(),
        });
    }
}

fn one_more_second(ctx: &Ctx) {
    let _ = ctx.pause(std::time::Duration::from_secs(1));
}
