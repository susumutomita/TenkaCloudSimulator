//! The choice of bands of an image by name, index or expression.
use super::{
    document::{clip, is_name, quote},
    image::{BAND_COST, Band, Budget},
    pattern::{MOST_BYTES, MOST_STEPS, Pattern},
    value::Value,
};
use crate::front::{Result, wrong};
use std::collections::BTreeSet;

/// The bands of an image in a computation.
pub const MOST_COMPUTED: usize = 100;

/// With patterns, a text that is not a name is an RE2 expression that matches
/// a whole name. Two bands never get the same name.
pub fn select(
    budget: &mut Budget<'_>,
    function: &str,
    bands: &[Band],
    selectors: &[Value],
    names: Option<&[Value]>,
    patterns: bool,
) -> Result<Vec<Band>> {
    let mut chosen: Vec<Band> = vec![];
    for selector in selectors {
        budget.tick()?;
        match selector {
            Value::Text(want) => {
                let pattern = if patterns && !is_name(want) {
                    Some(Pattern::new(want).ok_or_else(|| {
                        wrong(format!(
                            "{function}: {} is not an RE2 expression of at most {MOST_BYTES} bytes and {MOST_STEPS} instructions.",
                            quote(want)
                        ))
                    })?)
                } else {
                    None
                };
                let before = chosen.len();
                for band in bands {
                    budget.tick()?;
                    if pattern
                        .as_ref()
                        .map_or(*band.id == **want, |pattern| pattern.matches(&band.id))
                    {
                        chosen.push(band.clone());
                    }
                }
                if chosen.len() == before {
                    return Err(wrong(format!(
                        "{function}: Band pattern '{}' did not match any bands.",
                        clip(want)
                    )));
                }
            }
            Value::Number(want) => {
                let band = (*want >= 0.0 && want.fract() == 0.0)
                    .then(|| bands.get(*want as usize))
                    .flatten()
                    .ok_or_else(|| {
                        wrong(format!(
                            "{function}: The image has no band with the index {want}."
                        ))
                    })?;
                chosen.push(band.clone());
            }
            _ => {
                return Err(wrong(format!(
                    "{function}: A band is selected by its name or index."
                )));
            }
        }
        if chosen.len() > MOST_COMPUTED {
            return Err(wrong(format!(
                "{function}: An image has at most {MOST_COMPUTED} bands."
            )));
        }
    }
    let given = names.map_or(0, <[Value]>::len);
    if chosen.is_empty() || names.is_some() && given != chosen.len() {
        return Err(wrong(format!(
            "{function}: {} bands are selected and {given} new names are given.",
            chosen.len()
        )));
    }
    for (band, name) in chosen.iter_mut().zip(names.unwrap_or_default()) {
        band.id = name.text().unwrap_or_default().into();
    }
    let mut seen = BTreeSet::new();
    for band in &chosen {
        if !is_name(&band.id) || !seen.insert(&band.id) {
            return Err(wrong(format!(
                "{function}: The band name {} is used twice, or it does not have 1 to 100 letters, digits, hyphens and underscores.",
                quote(&band.id)
            )));
        }
    }
    budget.spend(chosen.len() as i64 * BAND_COST)?;
    Ok(chosen)
}
