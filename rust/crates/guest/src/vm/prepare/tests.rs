#![allow(
    clippy::disallowed_methods,
    reason = "test native preparation in temporary private directories"
)]
use super::super::network::{prepare_with_network, prepare_with_network_and_session};
use super::*;
use crate::bundle;
use flate2::{Compression, write::GzEncoder};
use std::{fs, os::unix::fs::PermissionsExt};

fn image() -> Vec<u8> {
    let mut data = vec![0; 512];
    data[..4].copy_from_slice(b"QFI\xfb");
    data[7] = 3;
    data[23] = 9;
    data[29] = 1;
    data[103] = 104;
    data
}
fn hash(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}
fn assets(parent: &Path, disk: &[u8]) -> Result<(Bundle, Layout)> {
    let mut tar = tar::Builder::new(GzEncoder::new(Vec::new(), Compression::fast()));
    let mut manifest = bundle::Manifest {
        os: if cfg!(target_os = "macos") {
            "darwin"
        } else {
            "linux"
        }
        .into(),
        arch: if cfg!(target_arch = "aarch64") {
            "arm64"
        } else {
            "amd64"
        }
        .into(),
        ..Default::default()
    };
    for (path, data, executable) in [
        ("emu", b"inert".as_slice(), true),
        ("bios", b"fw", false),
        ("disk", disk, false),
    ] {
        let mut header = tar::Header::new_ustar();
        header.set_path(path)?;
        header.set_size(data.len() as u64);
        header.set_mode(0o600);
        header.set_uid(0);
        header.set_gid(0);
        header.set_mtime(0);
        header.set_cksum();
        tar.append(&header, data)?;
        manifest.files.push(bundle::File {
            path: path.into(),
            size: data.len() as i64,
            sha256: hash(data),
            executable,
        });
    }
    let bytes = tar.into_inner()?.finish()?;
    manifest.archive_sha256 = hash(&bytes);
    Ok((
        bundle::extract(&|| false, parent, &bytes[..], &manifest)?,
        Layout {
            emulator: "emu".into(),
            firmware: "bios".into(),
            base_disk: "disk".into(),
        },
    ))
}
fn acquire() -> Intent {
    Intent {
        fence: "a".repeat(64),
        operation: 1,
        action: Action::Acquire,
        lease: String::new(),
    }
}
fn zero(bytes: &mut [u8; 16]) -> io::Result<()> {
    bytes.fill(0);
    Ok(())
}
fn network() -> Ipv4Network {
    Ipv4Network {
        mac_address: "02:00:00:00:00:04".into(),
        address: "10.0.0.4/24".into(),
        gateway: "10.0.0.1".into(),
    }
}
fn root() -> Result<tempfile::TempDir> {
    Ok(tempfile::Builder::new()
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir_in(fs::canonicalize("/tmp")?)?)
}

#[test]
fn private_copy_receipt_and_fixed_paused_plan() -> Result<()> {
    let parent = root()?;
    let path = parent.path();
    let disk = image();
    let (bundle, layout) = assets(path, &disk)?;
    let ctx = Context::default();
    let mut p = prepare(
        &ctx,
        path,
        &bundle,
        &layout,
        acquire(),
        b"opaque payload",
        zero,
    )?;
    let id = "00000000-0000-4000-8000-000000000000";
    let dir = p.directory();
    super::super::recover::inspect_prepared(&ctx, dir, p.record())?;
    assert_eq!(fs::metadata(dir)?.permissions().mode() & 0o777, 0o700);
    for (name, mode) in [
        ("root.qcow2", 0o600),
        ("seed.iso", 0o400),
        ("prepared.json", 0o400),
    ] {
        assert_eq!(
            fs::metadata(dir.join(name))?.permissions().mode() & 0o777,
            mode
        );
    }
    assert_eq!(fs::read(dir.join("root.qcow2"))?, disk);
    fs::write(dir.join("root.qcow2"), b"modified")?;
    assert_eq!(fs::read(bundle.path("disk")?)?, disk);
    let fence = acquire().fence;
    let seed = seed::build(
        &format!("vm-{fence}"),
        "guest-aaaaaaaaaaaa",
        b"opaque payload",
    )?;
    assert_eq!(fs::read(dir.join("seed.iso"))?, seed);
    let raw = fs::read_to_string(dir.join("prepared.json"))?;
    assert_eq!(
        raw,
        format!(
            r#"{{"version":1,"intent":{{"Fence":"{fence}","Operation":1,"Action":"acquire","Lease":""}},"lease":"vm-{fence}","uuid":"{id}","baseSha256":"{}","seedSha256":"{}"}}"#,
            hash(&disk),
            hash(&seed)
        )
    );
    assert_eq!(&serde_json::from_str::<Record>(&raw)?, p.record());
    assert!(!p.qmp_socket().exists() && !p.qga_socket().exists() && p.session_socket().is_none());
    let inv = p.invocation();
    assert!(inv.env.is_empty());
    assert_eq!(inv.executable, bundle.path("emu")?);
    let args = inv.args.join("\n");
    for part in [
        "-m\n1024",
        "-nic\nnone",
        "-S\n-uuid",
        "-no-user-config",
        "-nodefaults",
        "-monitor\nnone",
        "-serial\nnone",
        r#""backing":null"#,
        r#""read-only":true"#,
    ] {
        assert!(args.contains(part));
    }
    assert_eq!(
        args.contains(
            "-sandbox\non,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny"
        ),
        cfg!(target_os = "linux")
    );
    assert!(!args.contains("opaque payload"));
    assert!(p.set_memory(1023).is_err());
    p.set_memory(4096)?;
    assert!(p.set_memory(4097).is_err());
    assert!(p.invocation().args.windows(2).any(|v| v == ["-m", "4096"]));
    ctx.cancel();
    assert!(
        p.launch::<()>(&ctx, |_, _| panic!("unexpected handoff"))
            .is_err()
    );
    p.discard()?;
    p.discard()?;
    Ok(())
}

#[test]
fn network_seed_and_session_pin_are_explicit() -> Result<()> {
    let parent = root()?;
    let path = parent.path();
    let disk = image();
    let (bundle, layout) = assets(path, &disk)?;
    let ctx = Context::default();
    let data = b"\0\xff";
    let p = prepare_with_network(
        &ctx,
        path,
        &bundle,
        &layout,
        acquire(),
        data,
        network(),
        zero,
    )?;
    let seed = seed::build_with_network(&p.record().lease, "guest-aaaaaaaaaaaa", data, &network())?;
    assert_eq!(fs::read(p.directory().join("seed.iso"))?, seed);
    assert_eq!(p.record().seed_sha256, hash(&seed));
    assert_eq!(p.network(), Some(&network()));
    assert!(
        p.invocation()
            .args
            .windows(2)
            .any(|v| v == ["-nic", "none"])
    );
    assert!(
        prepare_with_network_and_session(
            &ctx,
            path,
            &bundle,
            &layout,
            acquire(),
            data,
            network(),
            &"0".repeat(64),
            zero
        )
        .is_err()
    );
    let s = prepare_with_network_and_session(
        &ctx,
        path,
        &bundle,
        &layout,
        acquire(),
        data,
        network(),
        &hash(&disk),
        zero,
    )?;
    assert_ne!(s.directory(), p.directory());
    super::super::recover::inspect_prepared(&ctx, p.directory(), p.record())?;
    super::super::recover::inspect_prepared(&ctx, s.directory(), s.record())?;
    assert!(super::super::recover::inspect_prepared(&ctx, s.directory(), p.record()).is_err());
    assert!(
        s.invocation()
            .args
            .join(" ")
            .contains("org.tenkacloud.session.0")
    );
    assert!(!s.session_socket().unwrap().exists());
    assert!(
        fs::read_to_string(s.directory().join("prepared.json"))?
            .starts_with(r#"{"sessionImageSha256":"#)
    );
    Ok(())
}

#[test]
fn rejected_inputs_leave_no_state() -> Result<()> {
    let source = root()?;
    let parent = root()?;
    let path = parent.path();
    let ctx = Context::default();
    for disk in [&[0; 71][..], &[0; 512], &image()[..104]] {
        let (bundle, layout) = assets(source.path(), disk)?;
        assert!(prepare(&ctx, path, &bundle, &layout, acquire(), b"x", zero).is_err());
    }
    let (bundle, layout) = assets(source.path(), &image())?;
    for intent in [
        Intent {
            fence: "A".repeat(64),
            ..acquire()
        },
        Intent {
            operation: 2,
            ..acquire()
        },
        Intent {
            action: Action::Contain,
            ..acquire()
        },
        Intent {
            lease: "in use".into(),
            ..acquire()
        },
    ] {
        assert!(prepare(&ctx, path, &bundle, &layout, intent, b"x", zero).is_err());
    }
    assert!(
        prepare_with_network(
            &ctx,
            path,
            &bundle,
            &layout,
            acquire(),
            b"x",
            Ipv4Network::default(),
            zero
        )
        .is_err()
    );
    assert!(
        prepare(&ctx, path, &bundle, &layout, acquire(), b"x", |_| Err(
            io::Error::other("entropy")
        ))
        .is_err()
    );
    let disk = bundle.path("disk")?;
    fs::set_permissions(&disk, fs::Permissions::from_mode(0o600))?;
    fs::write(disk, [0; 512])?;
    assert!(
        prepare(&ctx, path, &bundle, &layout, acquire(), b"x", zero)
            .unwrap_err()
            .to_string()
            .contains("integrity")
    );
    ctx.cancel();
    assert!(prepare(&ctx, path, &bundle, &layout, acquire(), b"x", zero).is_err());
    assert!(fs::read_dir(path)?.next().is_none());
    Ok(())
}

#[test]
fn header_and_endpoint_boundaries() {
    let mut data = image();
    assert!(validate_disk(&data, 512).is_ok());
    for (i, b) in [
        (0, 0),
        (7, 1),
        (8, 1),
        (16, 1),
        (23, 8),
        (23, 22),
        (24, 1),
        (29, 0),
        (32, 1),
        (60, 1),
        (64, 1),
        (72, 1),
        (103, 103),
    ] {
        let mut invalid = data.clone();
        invalid[i] = b;
        assert!(validate_disk(&invalid, 512).is_err(), "offset {i}");
    }
    assert!(validate_disk(&data, 511).is_err());
    assert!(validate_disk(&data[..103], 512).is_err());
    data[7] = 2;
    assert!(validate_disk(&data[..72], 512).is_ok());
    assert!(validate_disk(&data[..71], 512).is_err());
    let dir = "x".repeat(MAX_SOCKET_PATH - 9);
    assert!(valid_private_endpoints(Path::new(&dir), false));
    assert!(!valid_private_endpoints(Path::new(&dir), true));
    assert!(!valid_private_endpoints(Path::new(&(dir + "x")), false));
}

#[path = "../session.rs"]
mod session;

#[cfg(any(target_os = "linux", target_os = "macos"))]
#[test]
fn only_seeded_nic_replaces_disabled_device() -> Result<()> {
    use crate::net::{arp::Config, sessions::ProbeNic};
    let parent = root()?;
    let path = parent.path();
    let (bundle, layout) = assets(path, &image())?;
    let mut p = prepare_with_network(
        &Context::default(),
        path,
        &bundle,
        &layout,
        acquire(),
        b"#cloud-config\n",
        network(),
        zero,
    )?;
    let mac = [2, 0, 0, 0, 0, 4];
    let old = p.invocation();
    let inv = p.nic_invocation(mac)?;
    assert_eq!(inv.executable, old.executable);
    assert!(inv.env.is_empty());
    assert_eq!(p.invocation(), old);
    let mut args = inv.args;
    let n = args.iter().position(|x| x == "-netdev").unwrap();
    assert_eq!(args[n + 1], "socket,id=probe,fd=3");
    assert_eq!(args[n + 2], "-device");
    assert_eq!(
        args[n + 3],
        "virtio-net-pci,netdev=probe,mac=02:00:00:00:00:04,csum=off,gso=off,guest_tso4=off,guest_tso6=off,guest_ecn=off,guest_ufo=off,host_tso4=off,host_tso6=off,host_ecn=off,host_ufo=off"
    );
    assert!(args.iter().any(|x| x == "-S"));
    args.splice(n..n + 4, ["-nic".into(), "none".into()]);
    assert_eq!(args, old.args);
    assert!(p.nic_invocation([2, 0, 0, 0, 0, 5]).is_err());
    let denied = p
        .launch_persistent_nic(&Context::default(), [2, 0, 0, 0, 0, 5])
        .err()
        .unwrap();
    assert_eq!(denied.to_string(), "invalid VM NIC MAC");
    assert!(denied.launch.is_none());
    let nic = ProbeNic {
        peer_mac: mac,
        local_mac: [2, 0, 0, 0, 0, 1],
        peer_ip: "10.0.0.4".parse()?,
        local_ip: "10.0.0.1".parse()?,
        service_ports: vec![80],
    };
    let mut arp = Config {
        guest_ip: nic.peer_ip.into(),
        gateway_ip: nic.local_ip.into(),
        guest_mac: mac,
        gateway_mac: nic.local_mac,
    };
    assert!(p.matches_nic(&nic, &arp));
    arp.gateway_ip = "10.0.0.2".parse()?;
    assert!(!p.matches_nic(&nic, &arp));
    p.network = None;
    assert!(p.nic_invocation(mac).is_err());
    p.discard()
}
