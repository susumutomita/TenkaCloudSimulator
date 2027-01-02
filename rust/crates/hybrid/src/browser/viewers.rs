//! Mirrors the ports that the emulator has for distributions, when its listeners are
//! in another network namespace. Each listener serves just one distribution. A
//! distribution with a domain name needs no port of its own.
use super::{
    distribution::{Mirror, inventory},
    site::{self, Ending},
};
use crate::{clock::Ctx, emulator::Emulator, ports::Naming};
use openssl::ssl::SslAcceptor;
use std::{collections::BTreeMap, sync::Arc, time::Duration};
use tokio::sync::watch;

/// Follows the distributions until `ctx` ends.
pub fn follow(ctx: &Ctx, emulator: &Arc<Emulator>, tls: &SslAcceptor) {
    // The listener of a distribution ends with its sender.
    let mut live: BTreeMap<String, (String, watch::Sender<bool>)> = BTreeMap::new();
    let mut unavailable = false;
    loop {
        let next = inventory(ctx, emulator, Naming::None);
        if ctx.ended() {
            break;
        }
        if next.is_none() && !unavailable {
            crate::say(format_args!(
                "CloudFront inventory unavailable, closing local viewers"
            ));
        }
        unavailable = next.is_none();
        let next = next.unwrap_or_default();
        live.retain(|address, (id, stop)| {
            let stays = next.get(address) == Some(id);
            if !stays {
                stop.send_replace(true);
            }
            stays
        });
        for (address, id) in next {
            let port = address
                .rsplit(':')
                .next()
                .and_then(|port| port.parse().ok());
            let Some(port) = port.filter(|_| !live.contains_key(&address)) else {
                continue;
            };
            let Ok(listener) = site::bind(emulator.runtime(), port) else {
                continue;
            };
            let (stop, stopped) = watch::channel(false);
            let mirror = Mirror::new(emulator.clone(), address.clone(), id.clone());
            emulator.runtime().spawn(site::serve(
                listener,
                Some(tls.clone()),
                Arc::new(mirror),
                stopped,
                Ending::AtOnce,
            ));
            live.insert(address, (id, stop));
        }
        if ctx.pause(Duration::from_secs(1)).is_err() {
            break;
        }
    }
    for (_, stop) in live.into_values() {
        stop.send_replace(true);
    }
}
