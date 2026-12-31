//! Private file admission. Filesystem lookups, decoding and generation are
//! performed by the native adapters.
use core::ops::RangeInclusive;

pub fn check_file(
    regular: bool,
    len: u64,
    mode: Option<u32>,
    sizes: &RangeInclusive<usize>,
) -> bool {
    regular
        && mode.is_none_or(|bits| bits & 0o077 == 0)
        && usize::try_from(len).is_ok_and(|size| sizes.contains(&size))
}

pub fn operator_token(text: &str) -> Result<&str, &'static str> {
    let token = text.trim();
    if !(32..=256).contains(&token.len()) {
        return Err("invalid operator token file length");
    }
    Ok(token)
}

pub fn ssm_path<P: PartialEq + ?Sized>(key: &P, other: &P) -> Result<(), &'static str> {
    if key == other {
        return Err("use a dedicated SSM key file");
    }
    Ok(())
}
