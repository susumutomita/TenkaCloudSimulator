//! Seasonal empirical baseline for a single already aggregated target series.
//! Training, timestamps and SQLite ownership stay with the catalog adapter.
use std::collections::BTreeMap;
#[derive(PartialEq, Debug)]
pub enum Error {
    Frequency,
    Types,
    Series,
    Horizon,
    Limit,
}
pub(crate) fn season(frequency: &str) -> Result<usize, Error> {
    let split = frequency.bytes().take_while(u8::is_ascii_digit).count();
    let (digits, unit) = frequency.split_at(split);
    if digits.starts_with('0') || digits.len() > 2 {
        return Err(Error::Frequency);
    }
    let n = if digits.is_empty() {
        1
    } else {
        digits.parse().map_err(|_| Error::Frequency)?
    };
    match unit {
        "min" if 60 % n == 0 => Ok(1440 / n),
        "H" if 24 % n == 0 => Ok(24 / n),
        "D" if n == 1 => Ok(7),
        "W" if n == 1 => Ok(52),
        "M" if 12 % n == 0 => Ok(12 / n),
        "Y" => Ok(1),
        _ => Err(Error::Frequency),
    }
}
pub(crate) fn quantile(kind: &str) -> Result<(String, usize), Error> {
    if kind == "mean" {
        return Ok(("mean".into(), 0));
    }
    let digits = kind
        .strip_prefix("0.")
        .or_else(|| kind.strip_prefix('.'))
        .ok_or(Error::Types)?;
    if !(1..=2).contains(&digits.len()) || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(Error::Types);
    }
    let mut percent = digits.parse::<usize>().map_err(|_| Error::Types)?;
    if percent == 0 {
        return Err(Error::Types);
    }
    if digits.len() == 1 {
        percent *= 10
    }
    Ok((format!("p{percent}"), percent))
}
pub fn forecast(
    observed: &[f64],
    frequency: &str,
    horizon: usize,
    kinds: &[&str],
    item_count: usize,
) -> Result<BTreeMap<String, Vec<f64>>, Error> {
    if !(1..=500).contains(&horizon) {
        return Err(Error::Horizon);
    }
    if !(1..=5).contains(&kinds.len()) {
        return Err(Error::Types);
    }
    if item_count > 100_000 / (kinds.len() * horizon) {
        return Err(Error::Limit);
    }
    if observed.is_empty() || observed.len() > 100_000 || observed.iter().any(|v| !v.is_finite()) {
        return Err(Error::Series);
    }
    let mut season = season(frequency)?;
    if observed.len() < 2 * season {
        season = 1
    }
    let mut series = BTreeMap::new();
    for kind in kinds {
        let (key, p) = quantile(kind)?;
        if series
            .insert(key, (p, Vec::with_capacity(horizon)))
            .is_some()
        {
            return Err(Error::Types);
        }
    }
    for step in 0..horizon {
        if step >= season {
            for (_, values) in series.values_mut() {
                values.push(values[step - season]);
            }
            continue;
        }
        let start = (observed.len() + step) % season;
        let mut sample: Vec<_> = observed[start..].iter().step_by(season).copied().collect();
        sample.sort_by(f64::total_cmp);
        for (p, values) in series.values_mut() {
            let value = if *p == 0 {
                sample.iter().sum::<f64>() / sample.len() as f64
            } else {
                sample[(sample.len() * *p).div_ceil(100) - 1]
            };
            if !value.is_finite() {
                return Err(Error::Series);
            }
            values.push(value);
        }
    }
    Ok(series
        .into_iter()
        .map(|(key, (_, values))| (key, values))
        .collect())
}
