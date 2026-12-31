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

pub fn origin_bucket(domain: &str) -> Option<&str> {
    let bucket = domain.strip_suffix(".s3.amazonaws.com")?;
    let edge = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    let bytes = bucket.as_bytes();
    ((3..=63).contains(&bucket.len())
        && edge(bytes[0])
        && edge(bytes[bytes.len() - 1])
        && bucket.bytes().all(|b| edge(b) || matches!(b, b'-' | b'.')))
    .then_some(bucket)
}

pub fn local_methods(a: &str, b: &str) -> bool {
    matches!((a, b), ("GET", "HEAD") | ("HEAD", "GET"))
}

pub fn valid_ttls(min: i64, default: i64, max: i64) -> bool {
    0 <= min && min <= default && default <= max && max <= 86400
}

pub fn valid_labels(caller: &str, comment: &str, origin: &str) -> bool {
    (1..=128).contains(&caller.len())
        && caller.trim() == caller
        && comment.len() <= 128
        && (1..=128).contains(&origin.len())
}
