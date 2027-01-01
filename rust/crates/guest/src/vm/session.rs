//! Preparation and recovery must agree on whether a distinct session
//! endpoint is present. No control or data socket is opened in these tests.
use super::*;
use crate::vm::recover::inspect_prepared;

#[test]
fn session_socket_bounds_count_encoded_bytes() {
    for n in MAX_SOCKET_PATH - 14..=MAX_SOCKET_PATH - 8 {
        let dir = PathBuf::from(format!("/é{}", "x".repeat(n - 3)));
        assert_eq!(dir.as_os_str().len(), n);
        assert_eq!(
            valid_private_endpoints(&dir, false),
            n + "/qmp.sock".len() <= MAX_SOCKET_PATH
        );
        assert_eq!(
            valid_private_endpoints(&dir, true),
            n + "/session.sock".len() <= MAX_SOCKET_PATH
        );
    }
}

#[test]
fn session_requires_an_exact_pin_before_deployment() -> Result<()> {
    let source = root()?;
    let parent = root()?;
    let ctx = Context::default();
    let disk = image();
    let (bundle, layout) = assets(source.path(), &disk)?;
    let prepare_session = |pin: &str| {
        prepare_with_network_and_session(
            &ctx,
            parent.path(),
            &bundle,
            &layout,
            acquire(),
            b"unchanged",
            network(),
            pin,
            zero,
        )
    };
    for (pin, expected) in [
        ("", "pinned session image required"),
        ("BAD", "pinned session image required"),
        ("0".repeat(64).as_str(), "session image pin mismatch"),
    ] {
        assert_eq!(prepare_session(pin).unwrap_err().to_string(), expected);
        assert!(fs::read_dir(parent.path())?.next().is_none());
    }
    let result = prepare_session(&hash(&disk));
    if !cfg!(all(
        any(target_os = "linux", target_os = "macos"),
        any(target_arch = "x86_64", target_arch = "aarch64")
    )) {
        assert_eq!(
            result.unwrap_err().to_string(),
            "guest launch plan supports Linux and macOS on amd64 or arm64 only"
        );
        assert!(fs::read_dir(parent.path())?.next().is_none());
        return Ok(());
    }
    let pinned = result?;
    let plain = prepare_with_network(
        &ctx,
        parent.path(),
        &bundle,
        &layout,
        acquire(),
        b"unchanged",
        network(),
        zero,
    )?;
    assert_eq!(plain.record().seed_sha256, pinned.record().seed_sha256);
    assert!(plain.session_socket().is_none());
    assert!(
        !plain
            .invocation()
            .args
            .join(" ")
            .contains("org.tenkacloud.session.0")
    );
    let endpoint = pinned.session_socket().unwrap();
    assert_ne!(endpoint, pinned.qmp_socket());
    assert_ne!(endpoint, pinned.qga_socket());
    let args = pinned.invocation().args;
    for (id, path, device) in [
        ("session", endpoint, "org.tenkacloud.session.0"),
        ("qga", pinned.qga_socket(), "org.qemu.guest_agent.0"),
    ] {
        let channel = format!("socket,id={id},path={},server=on,wait=off", path.display());
        let device = format!("virtserialport,chardev={id},name={device}");
        assert_eq!(args.iter().filter(|s| **s == channel).count(), 1);
        assert_eq!(args.iter().filter(|s| **s == device).count(), 1);
    }
    let record: Record =
        serde_json::from_slice(&fs::read(pinned.directory().join("prepared.json"))?)?;
    assert_eq!(&record, pinned.record());
    assert_eq!(record.session_image_sha256, record.base_sha256);
    assert_eq!(record.base_sha256, hash(&disk));
    inspect_prepared(&ctx, pinned.directory(), &record)?;

    // Move only the fixture into the four-byte gap where both control
    // endpoints fit but the longer session socket cannot be represented.
    let width = MAX_SOCKET_PATH - 11 - parent.path().as_os_str().len() - 1;
    let moved = parent.path().join("x".repeat(width));
    fs::rename(pinned.directory(), &moved)?;
    assert!(valid_private_endpoints(&moved, false));
    assert!(!valid_private_endpoints(&moved, true));
    assert_eq!(
        inspect_prepared(&ctx, &moved, &record)
            .unwrap_err()
            .to_string(),
        "invalid private guest control path"
    );
    Ok(())
}
