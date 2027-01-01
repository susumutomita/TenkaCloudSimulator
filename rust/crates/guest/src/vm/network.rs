//! Static NoCloud seed metadata only. The invocation still has no NIC.
use super::prepare::{Layout, Prepared, materialize};
use crate::{bundle::Bundle, lease::Intent, qga::Context, seed::Ipv4Network};
use anyhow::Result;
use std::{io, path::Path};

#[allow(
    clippy::too_many_arguments,
    reason = "explicit preparation inputs plus injected entropy"
)]
pub fn prepare_with_network(
    ctx: &Context,
    parent: &Path,
    bundle: &Bundle,
    layout: &Layout,
    intent: Intent,
    user_data: &[u8],
    network: Ipv4Network,
    entropy: impl FnOnce(&mut [u8; 16]) -> io::Result<()>,
) -> Result<Prepared> {
    materialize(
        ctx,
        parent,
        bundle,
        layout,
        intent,
        user_data,
        Some(network),
        None,
        entropy,
    )
}

/// Opt in to a separate guest channel only for a pinned image. This does
/// not prove a live relay or replace binding to the actual guest UUID.
#[allow(
    clippy::too_many_arguments,
    reason = "explicit preparation inputs plus injected entropy"
)]
pub fn prepare_with_network_and_session(
    ctx: &Context,
    parent: &Path,
    bundle: &Bundle,
    layout: &Layout,
    intent: Intent,
    user_data: &[u8],
    network: Ipv4Network,
    image_sha256: &str,
    entropy: impl FnOnce(&mut [u8; 16]) -> io::Result<()>,
) -> Result<Prepared> {
    materialize(
        ctx,
        parent,
        bundle,
        layout,
        intent,
        user_data,
        Some(network),
        Some(image_sha256),
        entropy,
    )
}
