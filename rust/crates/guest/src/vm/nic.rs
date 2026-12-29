//! Match the immutable seed before constructing the fixed QEMU device.
//! The lifecycle owner must independently authorize and fence the launch.
use super::{launch::Invocation, prepare::Prepared};
use crate::{
    net::{arp::Config, sessions::ProbeNic},
    process::{self, NicLaunch, Spec, nic::BeginError},
    qga::Context,
};
use anyhow::{Result, ensure};
use std::net::IpAddr;

fn mac_string([a, b, c, d, e, f]: [u8; 6]) -> String {
    format!("{a:02x}:{b:02x}:{c:02x}:{d:02x}:{e:02x}:{f:02x}")
}
impl Prepared {
    pub fn matches_nic(&self, nic: &ProbeNic, arp: &Config) -> bool {
        self.network().is_some_and(|seed| {
            arp.gateway_ip.to_string() == seed.gateway
                && arp.guest_ip == IpAddr::V4(nic.peer_ip)
                && arp.guest_mac == nic.peer_mac
                && seed
                    .address
                    .split_once('/')
                    .is_some_and(|(ip, _)| ip == nic.peer_ip.to_string())
                && seed.mac_address == mac_string(nic.peer_mac)
        })
    }

    pub fn nic_invocation(&self, mac: [u8; 6]) -> Result<Invocation> {
        let address = mac_string(mac);
        ensure!(
            mac != [0; 6]
                && mac[0] & 1 == 0
                && self.network().is_some_and(|n| n.mac_address == address),
            "invalid VM NIC MAC"
        );
        let mut inv = self.invocation();
        let mut slots = inv
            .args
            .windows(2)
            .enumerate()
            .filter_map(|(i, pair)| (pair == ["-nic", "none"]).then_some(i));
        let index = slots
            .next()
            .ok_or_else(|| anyhow::anyhow!("canonical disabled NIC missing"))?;
        ensure!(slots.next().is_none(), "duplicate NIC option");
        let device = format!(
            "virtio-net-pci,netdev=probe,mac={address},csum=off,gso=off,guest_tso4=off,guest_tso6=off,guest_ecn=off,guest_ufo=off,host_tso4=off,host_tso6=off,host_ecn=off,host_ufo=off"
        );
        inv.args.splice(
            index..index + 2,
            [
                "-netdev".into(),
                "socket,id=probe,fd=3".into(),
                "-device".into(),
                device,
            ],
        );
        Ok(inv)
    }
    /// Preserve a partial ownership receipt even when acquisition fails.
    pub fn launch_persistent_nic(
        &self,
        ctx: &Context,
        mac: [u8; 6],
    ) -> Result<NicLaunch, BeginError> {
        let inv = self
            .nic_invocation(mac)
            .map_err(|e| process::Error::from(std::io::Error::other(e)))?;
        process::begin_nic_launch(
            ctx,
            Spec {
                executable: inv.executable,
                args: inv.args,
                env: inv.env,
            },
        )
    }
}
