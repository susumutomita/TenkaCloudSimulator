//! ARM composite format strings and invariant-culture numeric specifiers.
use super::*;

const BAD_NUMBER: &str = "the number format is not supported.";

fn grouped(digits: &str) -> String {
    let (whole, rest) = digits.split_at(digits.find('.').unwrap_or(digits.len()));
    let mut out = String::new();
    for (i, digit) in whole.chars().enumerate() {
        if i > 0 && (whole.len() - i).is_multiple_of(3) {
            out.push(',');
        }
        out.push(digit);
    }
    out.push_str(rest);
    out
}

fn general(n: f64, precision: usize) -> String {
    if precision == 0 {
        return decimal_text(n);
    }
    // Choose the notation after rounding to the requested significant digits.
    let scientific = format!("{n:.places$e}", places = precision - 1);
    let (mantissa, power) = scientific.split_once('e').unwrap();
    let exponent = power.parse::<i32>().unwrap();
    let trim = |s: &str| {
        if s.contains('.') {
            s.trim_end_matches('0').trim_end_matches('.').to_string()
        } else {
            s.to_string()
        }
    };
    if exponent < -4 || exponent >= precision as i32 {
        format!("{}e{exponent:+03}", trim(mantissa))
    } else {
        let places = (precision as i32 - 1 - exponent) as usize;
        trim(&format!("{n:.places$}"))
    }
}

fn number(value: &Data, spec: &str) -> Result<String, String> {
    let n = value
        .number()
        .ok_or_else(|| format!("a number format needs a number, got {}.", value.kind()))?;
    let spec = if spec.is_empty() { "G" } else { spec };
    let kind = spec.as_bytes()[0];
    let precision = if spec.len() > 1 {
        let p = spec
            .get(1..)
            .and_then(|s| s.parse::<i32>().ok())
            .filter(|n| (0..=30).contains(n))
            .ok_or(BAD_NUMBER)?;
        Some(p as usize)
    } else {
        None
    };
    let sign = if n < 0.0 { "-" } else { "" };
    match kind {
        b'G' | b'g' => {
            let p = precision.unwrap_or(0);
            if let Integer(i) = value
                && p == 0
            {
                return Ok(i.to_string());
            }
            Ok(general(n, p))
        }
        b'D' | b'd' | b'X' | b'x' => {
            let Integer(i) = value else {
                return Err("the number format needs an integer.".into());
            };
            let width = precision.unwrap_or(0);
            if matches!(kind, b'D' | b'd') {
                return Ok(format!("{sign}{:0width$}", i.unsigned_abs()));
            }
            let bits = if *i < 0 && *i >= i32::MIN as i64 {
                *i as u32 as u64
            } else {
                *i as u64
            };
            Ok(if kind == b'X' {
                format!("{bits:0width$X}")
            } else {
                format!("{bits:0width$x}")
            })
        }
        b'N' | b'n' | b'F' | b'f' | b'P' | b'p' | b'C' | b'c' => {
            let p = precision.unwrap_or(2);
            let kind = kind.to_ascii_uppercase();
            let digits = if kind == b'P' {
                let scaled = n.abs() * 100.0;
                if scaled.is_infinite() {
                    "+Inf".into()
                } else {
                    format!("{scaled:.p$}")
                }
            } else if let Integer(i) = value {
                let mut digits = i.unsigned_abs().to_string();
                if p > 0 {
                    digits.push('.');
                    digits.push_str(&"0".repeat(p));
                }
                digits
            } else {
                format!("{:.p$}", n.abs())
            };
            Ok(match kind {
                b'F' => format!("{sign}{digits}"),
                b'P' => format!("{sign}{} %", grouped(&digits)),
                b'C' if n < 0.0 => format!("(¤{})", grouped(&digits)),
                b'C' => format!("¤{}", grouped(&digits)),
                _ => format!("{sign}{}", grouped(&digits)),
            })
        }
        _ => Err(BAD_NUMBER.into()),
    }
}

impl Budget<'_> {
    pub(super) fn composite(&mut self, args: &[Data]) -> Result<Data, String> {
        let mut rest = args[0].text_arg()?;
        let values = &args[1..];
        let mut out = String::new();
        while let Some(at) = rest.find(['{', '}']) {
            self.step(1)?;
            out.push_str(&rest[..at]);
            let brace = rest.as_bytes()[at];
            rest = &rest[at + 1..];
            if rest.as_bytes().first() == Some(&brace) {
                out.push(brace as char);
                rest = &rest[1..];
                continue;
            }
            let Some((item, tail)) = rest.split_once('}').filter(|_| brace == b'{') else {
                return Err("the format string has an unbalanced brace.".into());
            };
            rest = tail;
            let (slot, format) = item
                .split_once(':')
                .map_or((item, None), |(s, f)| (s, Some(f)));
            let (position, alignment) = slot
                .split_once(',')
                .map_or((slot, None), |(s, a)| (s, Some(a)));
            let value = position
                .trim()
                .parse::<i64>()
                .ok()
                .and_then(|n| usize::try_from(n).ok())
                .and_then(|i| values.get(i))
                .ok_or("a format item does not name an argument.")?;
            let text = match format {
                Some(spec) if !matches!(value, Text(_)) => Arc::from(number(value, spec)?),
                _ => self.as_text(value)?,
            };
            let width = match alignment {
                None => 0,
                Some(s) => s
                    .trim()
                    .parse::<i32>()
                    .ok()
                    .filter(|v| (-1000..=1000).contains(v))
                    .ok_or("a format alignment is not supported.")?,
            };
            // The simulator measures alignment in UTF-8 bytes. Charge each
            // substitution before appending, then charge the joined result.
            let pad = (width.unsigned_abs() as usize).saturating_sub(text.len());
            self.grow(text.len() + pad)?;
            if width > 0 {
                out.extend(core::iter::repeat_n(' ', pad));
            }
            out.push_str(&text);
            if width < 0 {
                out.extend(core::iter::repeat_n(' ', pad));
            }
        }
        self.grow(out.len().saturating_add(rest.len()))?;
        out.push_str(rest);
        Ok(Text(out.into()))
    }
}

#[cfg(test)]
mod tests {
    use super::super::super::parse;
    use super::*;

    #[test]
    fn composite_precision_alignment_and_charges() {
        let mut check = || Ok(());
        let mut b = Budget::new(1000, 1000, &mut check);
        let d = Dialect::Template;
        for (s, expected) in [
            (
                "format('{0,-4}|{1:N2}|{{x}}', 'ab', -1234)",
                "ab  |-1,234.00|{x}",
            ),
            (
                "format('{0:F1} {1:P0} {2:X} {3:x4} {4:G}', 5, 1, -1, 10, 3)",
                "5.0 100 % FFFFFFFF 000a 3",
            ),
            (
                "format('{0:D3} {1:C0} {2:G3}',-5,-3,1234)",
                "-005 (¤3) 1.23e+03",
            ),
            ("format('{0,4}', '雪')", " 雪"),
            (
                "format('{0:N0}',9223372036854775807)",
                "9,223,372,036,854,775,807",
            ),
        ] {
            assert_eq!(
                b.eval(&parse(s, d).unwrap(), d),
                Ok(Text(expected.into())),
                "{s}"
            );
        }
        for s in [
            "format('{0:X}',float(1))",
            "format('{1}',2)",
            "format('{0',1)",
            "format('{0,1001}',1)",
            "format('{0:F31}',1)",
        ] {
            assert!(b.eval(&parse(s, d).unwrap(), d).is_err(), "{s}");
            assert!(b.spent().is_none());
        }
        let n = parse("format('a{0,4}',1)", d).unwrap();
        // One step per expression node and one per placeholder. Both the
        // aligned value and the final joined text consume the text budget.
        for (steps, bytes) in [(4, 9), (3, 9), (4, 8)] {
            let mut b = Budget::new(steps, bytes, &mut check);
            if (steps, bytes) == (4, 9) {
                assert_eq!(b.eval(&n, d), Ok(Text("a   1".into())));
            } else {
                assert!(b.eval(&n, d).is_err());
                assert_eq!(b.measure(&Null).unwrap_err(), b.spent().unwrap());
            }
        }
    }
}
