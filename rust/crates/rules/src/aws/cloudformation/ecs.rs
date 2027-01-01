//! Task family and Fargate size constraints on decoded properties.
use alloc::string::String;

// strconv.ParseFloat also accepts separators and hexadecimal literals. Only
// positive finite numbers can yield a supported Fargate size.
fn quantity(raw: &str) -> Option<f64> {
    fn digits(text: &str, radix: u32) -> Option<String> {
        let bytes = text.as_bytes();
        for (i, b) in bytes.iter().enumerate() {
            if *b == b'_'
                && (i == 0
                    || !(bytes[i - 1] as char).is_digit(radix)
                    || !(*bytes.get(i + 1)? as char).is_digit(radix))
            {
                return None;
            }
        }
        Some(text.replace('_', ""))
    }
    let Some(hex) = raw.strip_prefix('+').unwrap_or(raw).strip_prefix("0x") else {
        return digits(raw, 10)?.parse().ok();
    };
    let (fraction, power) = hex.split_once('p')?;
    let fraction = if let Some(f) = fraction.strip_prefix('_') {
        if !f.as_bytes().first()?.is_ascii_hexdigit() {
            return None;
        }
        f
    } else {
        fraction
    };
    let fraction = digits(fraction, 16)?;
    let mut power = digits(power, 10)?.parse::<i64>().ok()?;
    let (whole, part) = fraction.split_once('.').unwrap_or((&fraction, ""));
    power = power.checked_sub(4 * part.len() as i64)?;
    let mut bits = 0u64;
    // Keep guard bits plus a sticky bit so the cast rounds once to binary64.
    for digit in whole.chars().chain(part.chars()) {
        let next = u64::from(digit.to_digit(16)?);
        if bits < 1 << 56 {
            bits = bits * 16 + next;
        } else {
            bits |= u64::from(next != 0);
            power = power.checked_add(4)?;
        }
    }
    if !(-128..=128).contains(&power) {
        return None;
    }
    Some(bits as f64 * f64::from_bits(((1023 + power) as u64) << 52))
}

fn units(value: Option<&str>, unit: &str) -> Option<i64> {
    let text = value?.trim().to_ascii_lowercase();
    if let Some(raw) = text.strip_suffix(unit) {
        let number = quantity(raw.trim())?;
        return (number > 0.).then_some((number * 1024.) as i64);
    }
    text.parse::<i64>().ok().filter(|n| *n > 0)
}

fn supported(cpu: i64, memory: i64) -> bool {
    let within = |low: i64, high: i64, step: i64| {
        (low..=high).contains(&memory) && (memory - low) % step == 0
    };
    match cpu {
        256 => matches!(memory, 512 | 1024 | 2048),
        512 => within(1024, 4096, 1024),
        1024 => within(2048, 8192, 1024),
        2048 => within(4096, 16384, 1024),
        4096 => within(8192, 30720, 1024),
        8192 => within(16384, 61440, 4096),
        16384 => within(32768, 122880, 8192),
        _ => false,
    }
}

pub fn validate(
    family: &str,
    fargate: bool,
    network: Option<&str>,
    cpu: Option<&str>,
    memory: Option<&str>,
) -> Result<(), &'static str> {
    if !(1..=255).contains(&family.len())
        || !family
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
    {
        return Err(
            "Task definition families contain up to 255 letters, numbers, hyphens and underscores.",
        );
    }
    if fargate {
        if network != Some("awsvpc") {
            return Err("Fargate task definitions require the awsvpc network mode.");
        }
        if !units(cpu, "vcpu")
            .zip(units(memory, "gb"))
            .is_some_and(|(cpu, mem)| supported(cpu, mem))
        {
            return Err(
                "Fargate task definitions require a supported task-level cpu and memory combination.",
            );
        }
    }
    Ok(())
}

#[test]
fn fargate_units_and_limits() {
    for (cpu, mem, ok) in [
        ("0x1p-2 vCPU", "0.5 GB", true),
        ("1_024", "2 GB", false),
        ("1.0_0 vCPU", "2 GB", true),
        ("4096", "31 GB", false),
        ("8 vcpu", "18 gb", false),
        ("16 vcpu", "120 gb", true),
    ] {
        assert_eq!(
            validate("example", true, Some("awsvpc"), Some(cpu), Some(mem)).is_ok(),
            ok
        );
    }
}
