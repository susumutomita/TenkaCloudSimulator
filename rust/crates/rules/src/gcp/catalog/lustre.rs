//! Capacities of Managed Lustre by performance tier.
//! <https://docs.cloud.google.com/managed-lustre/docs/performance-tiers>
use alloc::{format, string::String};

/// Capacities up to `threshold` are multiples of `step`, the smallest one.
/// Larger ones are multiples of `wide`.
struct Tier {
    step: i64,
    threshold: i64,
    wide: i64,
    most: i64,
}

/// A tier by its throughput in MBps per TiB. 0 is the Dynamic tier.
fn tier(throughput: i64) -> Option<Tier> {
    let [step, threshold, wide, most] = match throughput {
        1000 => [9_000, 2_556_000, 72_000, 10_008_000],
        500 => [18_000, 5_112_000, 144_000, 20_016_000],
        250 => [36_000, 10_224_000, 288_000, 40_032_000],
        125 => [72_000, 20_448_000, 72_000, 20_448_000],
        0 => [472_000, 84_016_000, 472_000, 84_016_000],
        _ => return None,
    };
    Some(Tier {
        step,
        threshold,
        wide,
        most,
    })
}

/// Check the tier and the capacity. An instance never shrinks, and one within
/// the small steps never grows beyond them.
/// <https://docs.cloud.google.com/managed-lustre/docs/increase-capacity>
pub fn capacity(
    mode: &str,
    throughput: i64,
    capacity: i64,
    before: Option<i64>,
) -> Result<(), String> {
    let cached = mode == "DEFAULT_CACHE";
    if !cached && mode != "DISABLED" {
        return Err("Field 'dynamicTierOptions.mode' must be DISABLED or DEFAULT_CACHE.".into());
    }
    if cached && throughput != 0 {
        return Err(
            "Field 'perUnitStorageThroughput' must be 0 or absent on the Dynamic tier.".into(),
        );
    }
    let tier = tier(throughput)
        .filter(|_| cached || throughput != 0)
        .ok_or("Field 'perUnitStorageThroughput' must be 125, 250, 500 or 1000 unless 'dynamicTierOptions.mode' is DEFAULT_CACHE.")?;
    let (mut step, mut least, mut most) = (tier.step, tier.step, tier.threshold);
    if most < tier.most && before.unwrap_or(capacity) > most {
        step = tier.wide;
        least = (most / tier.wide + 1) * tier.wide;
        most = tier.most;
    }
    least = least.max(before.unwrap_or_default());
    if capacity < least || capacity > most || capacity % step != 0 {
        return Err(format!(
            "Field 'capacityGib' must be a multiple of {step} from {least} to {most} for this instance. Capacity never decreases, and an instance created in the smaller steps of its tier cannot leave them."
        ));
    }
    Ok(())
}

#[test]
fn capacities_keep_to_their_steps() {
    assert!(capacity("DISABLED", 1000, 9_000, None).is_ok());
    assert!(capacity("DISABLED", 1000, 10_000, None).is_err());
    // Above the threshold only the wide steps count.
    assert!(capacity("DISABLED", 1000, 2_592_000, None).is_ok());
    assert!(capacity("DISABLED", 1000, 2_565_000, None).is_err());
    assert!(capacity("DISABLED", 1000, 2_592_000, Some(9_000)).is_err());
    assert!(capacity("DISABLED", 1000, 9_000, Some(18_000)).is_err());
    assert!(capacity("DEFAULT_CACHE", 0, 472_000, None).is_ok());
    assert!(capacity("DISABLED", 0, 472_000, None).is_err());
    assert!(capacity("OTHER", 125, 72_000, None).is_err());
}
