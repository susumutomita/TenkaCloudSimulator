//! Pure checks on already typed data. The guest always uses TCG.
use super::RuntimeFile;
use anyhow::{Result, ensure};

pub const DEFAULT_LIFETIME_MS: i64 = 8 * 60 * 60 * 1000;
pub const MAX_LIFETIME_MS: i64 = 24 * 60 * 60 * 1000;
const MAX_CLOCK_MS: i64 = (1 << 53) - 1;

pub const fn platform_supported() -> bool {
    cfg!(all(
        any(target_os = "linux", target_os = "macos"),
        any(target_arch = "x86_64", target_arch = "aarch64")
    ))
}

pub fn validate_platform() -> Result<()> {
    ensure!(
        platform_supported(),
        "Battle runtime requires Linux or macOS on amd64 or arm64"
    );
    Ok(())
}

fn digest(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
}

pub(super) fn canonical(name: &[u8]) -> bool {
    name == b"/"
        || name.strip_prefix(b"/").is_some_and(|path| {
            path.split(|b| *b == b'/')
                .all(|s| !matches!(s, b"" | b"." | b".."))
        })
}

pub(super) fn paths_and_pins(cfg: &RuntimeFile) -> Result<()> {
    ensure!(digest(&cfg.manifest_sha256), "invalid manifest pin");
    ensure!(
        cfg.session_image_sha256.is_empty() || digest(&cfg.session_image_sha256),
        "invalid session image pin"
    );
    ensure!(
        canonical(cfg.runtime_directory.as_bytes()),
        "absolute private runtime directory required"
    );
    Ok(())
}

fn alias(id: &str) -> bool {
    id.strip_prefix("ami-").is_some_and(|s| {
        (8..=32).contains(&s.len()) && s.bytes().all(|c| matches!(c,b'0'..=b'9'|b'a'..=b'f'))
    })
}

pub(super) fn limits(cfg: &mut RuntimeFile, now: i64) -> Result<()> {
    if cfg.lifetime_until_ms == 0 {
        cfg.lifetime_until_ms = now.saturating_add(DEFAULT_LIFETIME_MS);
    }
    let end = cfg.lifetime_until_ms;
    let clock = &cfg.clock;
    ensure!(
        end > now
            && end <= now.saturating_add(MAX_LIFETIME_MS)
            && (1..=now).contains(&clock.valid_from_ms)
            && (end..=MAX_CLOCK_MS).contains(&clock.valid_until_ms)
            && (1..=64).contains(&clock.domain.len())
            && clock
                .domain
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-')),
        "invalid bounded runtime lifetime or clock domain"
    );
    ensure!(
        (1..=16).contains(&cfg.image_ids.len()),
        "explicit image aliases required"
    );
    for (i, id) in cfg.image_ids.iter().enumerate() {
        ensure!(
            alias(id) && !cfg.image_ids[..i].contains(id),
            "invalid image alias"
        );
    }
    let roles = [
        &cfg.layout.emulator,
        &cfg.layout.firmware,
        &cfg.layout.base_disk,
    ];
    for role in roles {
        // fs.ValidPath admits colon and backslash. Bundle extraction applies
        // its own stricter portable-path checks at a later stage.
        ensure!(
            role.split('/').all(|part| !matches!(part, "" | "." | "..")),
            "invalid bundle layout"
        );
    }
    ensure!(
        roles[0] != roles[1] && roles[0] != roles[2] && roles[1] != roles[2],
        "overlapping bundle roles"
    );
    Ok(())
}
