//! Forecast dataset and group constraints after shape validation.
pub const GROUP_LIMIT: usize = 3;

fn frequency(value: &str) -> bool {
    let split = value.bytes().take_while(u8::is_ascii_digit).count();
    let (digits, unit) = value.split_at(split);
    let max = match unit {
        "min" if !digits.is_empty() => 59,
        "H" => 23,
        "D" => 6,
        "W" => 4,
        "M" => 11,
        "Y" => 1,
        _ => return false,
    };
    !digits.starts_with('0') && split <= 2 && digits.parse::<u8>().unwrap_or(1) <= max
}

pub fn valid_dataset(kind: &str, interval: Option<&str>, encrypted: bool) -> bool {
    !encrypted
        && (kind != "RELATED_TIME_SERIES" || interval.is_some())
        && interval.is_none_or(frequency)
}

pub fn valid_tag_key(key: &str) -> bool {
    !key.get(..4).is_some_and(|s| s.eq_ignore_ascii_case("aws:"))
}

pub fn accepts_member<'a>(
    group_domain: &str,
    domain: &str,
    kind: &str,
    mut seen: impl Iterator<Item = &'a str>,
) -> bool {
    group_domain == domain && !seen.any(|t| t == kind)
}
