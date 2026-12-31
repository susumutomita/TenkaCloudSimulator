//! Local viewer decisions over a trusted clock and a single origin snapshot.
pub fn age(now: f64, inserted: f64, expires: f64) -> Option<i64> {
    (inserted <= now && now < expires).then_some((now - inserted) as i64)
}

pub fn fits(entries: i64, stored: i64, incoming: usize) -> bool {
    entries < 128 && stored + incoming as i64 <= 32 << 20
}

pub fn viewer_key(key: &str) -> bool {
    key.len() <= 1024
        && key
            .as_bytes()
            .first()
            .is_some_and(u8::is_ascii_alphanumeric)
        && key
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._/-".contains(&b))
        && key.split('/').all(|part| !matches!(part, "" | "." | ".."))
}
