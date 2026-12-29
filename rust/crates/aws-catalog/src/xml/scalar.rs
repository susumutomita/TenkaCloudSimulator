use serde_json::Value;

pub(super) fn text(body: &mut String, text: &str) {
    for c in text.chars() {
        match c {
            '&' => body.push_str("&amp;"),
            '<' => body.push_str("&lt;"),
            '>' => body.push_str("&gt;"),
            '"' => body.push_str("&#34;"),
            '\'' => body.push_str("&#39;"),
            '\t' => body.push_str("&#x9;"),
            '\n' => body.push_str("&#xA;"),
            '\r' => body.push_str("&#xD;"),
            _ if c < ' ' || matches!(c, '\u{fffe}' | '\u{ffff}') => body.push('�'),
            _ => body.push(c),
        }
    }
}

// strconv.FormatFloat(v, 'g', -1, 64). Use shortest precision but round
// halfway values to even, as in the CloudWatch XML projection.
pub(crate) fn float(v: f64) -> String {
    let shortest = format!("{v:e}");
    let Some((digits, exponent)) = shortest.split_once('e') else {
        return v.to_string();
    };
    let exp = exponent.parse::<i32>().expect("decimal exponent");
    let precision = digits
        .split_once('.')
        .map_or(0, |(_, fraction)| fraction.len());
    if (-4..6).contains(&exp) {
        let places = (precision as i32 - exp).max(0) as usize;
        return format!("{v:.places$}");
    }
    let rounded = format!("{v:.precision$e}");
    let mantissa = rounded.split_once('e').map_or(digits, |(m, _)| m);
    format!("{mantissa}e{exp:+03}")
}

pub(super) fn write(body: &mut String, value: &Value) {
    match value {
        Value::Null => body.push_str("&lt;nil&gt;"),
        Value::String(s) => text(body, s),
        Value::Bool(b) => body.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) if n.is_f64() => body.push_str(&float(n.as_f64().unwrap())),
        Value::Number(n) => body.push_str(&n.to_string()),
        Value::Array(items) => {
            body.push('[');
            for (i, item) in items.iter().enumerate() {
                if i > 0 {
                    body.push(' ');
                }
                write(body, item);
            }
            body.push(']');
        }
        Value::Object(map) => {
            body.push_str("map[");
            let mut keys: Vec<_> = map.keys().collect();
            keys.sort_unstable();
            for (i, key) in keys.into_iter().enumerate() {
                if i > 0 {
                    body.push(' ');
                }
                text(body, key);
                body.push(':');
                write(body, &map[key]);
            }
            body.push(']');
        }
    }
}

#[test]
fn query_shortest_digits_and_exponent_cutoffs() {
    assert_eq!(float(-0.0), "-0");
    assert_eq!(float(0.0001), "0.0001");
    assert_eq!(float(0.00001), "1e-05");
    assert_eq!(float(100_000.0), "100000");
    assert_eq!(float(1_000_000.0), "1e+06");
    assert_eq!(float(2f64.powi(50) + 0.25), "1.1258999068426242e+15");
}
