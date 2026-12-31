//! Built-in mapping for a single ASC X12 850 purchase order (004010).
//! The job reader enforces its own input byte limit before transformation.

use serde::{Serialize, Serializer};
use serde_json::value::RawValue;

const MAX_LINES: usize = 200;
type Segment<'a> = Vec<&'a [u8]>;

fn field<'a>(s: &[&'a [u8]], i: usize) -> &'a [u8] {
    s.get(i).copied().unwrap_or_default()
}

// Go splits segments on one byte, but converts the element byte to
// a Unicode character before splitting the fields.
fn elements<'a>(mut line: &'a [u8], delimiter: &[u8]) -> Segment<'a> {
    let mut fields = Vec::new();
    while let Some(at) = line.windows(delimiter.len()).position(|s| s == delimiter) {
        fields.push(&line[..at]);
        line = &line[at + delimiter.len()..];
    }
    fields.push(line);
    fields
}

fn envelope(input: &[u8]) -> Result<Vec<Segment<'_>>, String> {
    let space = |b: &u8| matches!(*b, b' ' | b'\t' | b'\r' | b'\n');
    let mut text = input.strip_prefix(b"\xef\xbb\xbf").unwrap_or(input);
    while text.first().is_some_and(space) {
        text = &text[1..]
    }
    if text.len() < 106 || !text.starts_with(b"ISA") {
        return Err("The file does not start with a 106-character ISA segment.".into());
    }
    if text[3] == text[105] {
        return Err("The ISA segment declares unusable delimiters.".into());
    }
    let element = char::from(text[3]).to_string();
    let segments: Vec<_> = text
        .split(|b| *b == text[105])
        .filter_map(|mut s| {
            while s.first().is_some_and(space) {
                s = &s[1..]
            }
            while s.last().is_some_and(space) {
                s = &s[..s.len() - 1]
            }
            (!s.is_empty()).then(|| elements(s, element.as_bytes()))
        })
        .collect();
    if segments.len() < 7 {
        return Err("The interchange is too short to hold a purchase order.".into());
    }
    let (isa, gs, st) = (&segments[0], &segments[1], &segments[2]);
    if isa.len() != 17 || isa[0] != b"ISA" {
        return Err("The ISA segment must have 16 elements.".into());
    }
    if gs[0] != b"GS" || field(gs, 8) != b"004010" {
        return Err("Only functional groups of version 004010 (GS08) are supported.".into());
    }
    if st[0] != b"ST" || field(st, 1) != b"850" || field(st, 2).is_empty() {
        return Err("Only transaction set 850 (ST01) is supported.".into());
    }
    let last = segments.len() - 1;
    let (iea, ge, se) = (&segments[last], &segments[last - 1], &segments[last - 2]);
    if iea[0] != b"IEA" || field(iea, 1) != b"1" || field(iea, 2) != isa[13] {
        return Err(
            "IEA must close exactly one functional group with the ISA13 control number.".into(),
        );
    }
    if ge[0] != b"GE" || field(ge, 1) != b"1" || field(ge, 2) != field(gs, 6) {
        return Err(
            "GE must close exactly one transaction set with the GS06 control number.".into(),
        );
    }
    if se[0] != b"SE" || field(se, 2) != field(st, 2) {
        return Err("SE must close the transaction set with the ST02 control number.".into());
    }
    let count = segments.len() - 4;
    if std::str::from_utf8(field(se, 1))
        .ok()
        .and_then(|s| s.parse::<usize>().ok())
        != Some(count)
    {
        return Err(format!(
            "SE01 does not equal the {count} segments from ST to SE."
        ));
    }
    Ok(segments)
}

fn date(bytes: &[u8]) -> Option<String> {
    if bytes.len() != 8 || !bytes.iter().all(u8::is_ascii_digit) {
        return None;
    }
    let s = std::str::from_utf8(bytes).ok()?;
    let month = time::Month::try_from(s[4..6].parse::<u8>().ok()?).ok()?;
    time::Date::from_calendar_date(s[..4].parse().ok()?, month, s[6..].parse().ok()?).ok()?;
    Some(format!("{}-{}-{}", &s[..4], &s[4..6], &s[6..]))
}

// Preserve struct field order for MarshalIndent. Escape invalid UTF-8
// bytes individually as encoding/json does, without changing valid U+FFFD.
#[derive(Default)]
struct Text<'a>(&'a [u8]);
impl Text<'_> {
    fn empty(&self) -> bool {
        self.0.is_empty()
    }
}
impl Serialize for Text<'_> {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        use serde::ser::Error;
        let mut out = vec![b'"'];
        for chunk in self.0.utf8_chunks() {
            let literal = serde_json::to_string(chunk.valid())
                .map_err(S::Error::custom)?
                .replace('&', r"\u0026")
                .replace('<', r"\u003c")
                .replace('>', r"\u003e")
                .replace('\u{2028}', r"\u2028")
                .replace('\u{2029}', r"\u2029");
            let literal = literal.as_bytes();
            out.extend_from_slice(&literal[1..literal.len() - 1]);
            for _ in chunk.invalid() {
                out.extend_from_slice(br"\ufffd")
            }
        }
        out.push(b'"');
        let value = serde_json::from_slice::<&RawValue>(&out).map_err(S::Error::custom)?;
        value.serialize(s)
    }
}

#[derive(Serialize, Default)]
#[serde(rename_all = "camelCase")]
struct Address<'a> {
    #[serde(skip_serializing_if = "Text::empty")]
    name: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    address: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    city: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    state: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    postal_code: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    country: Text<'a>,
}
#[derive(Serialize, Default)]
#[serde(rename_all = "camelCase")]
struct Line<'a> {
    #[serde(skip_serializing_if = "Text::empty")]
    line_number: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    quantity: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    unit_of_measure: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    unit_price: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    product_id: Text<'a>,
    #[serde(skip_serializing_if = "Text::empty")]
    description: Text<'a>,
}
#[derive(Serialize, Default)]
#[serde(rename_all = "camelCase")]
struct Order<'a> {
    po_number: Text<'a>,
    #[serde(skip_serializing_if = "Option::is_none")]
    order_date: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    ship_to: Option<Address<'a>>,
    line_items: Vec<Line<'a>>,
}

pub(super) fn transform(input: &[u8]) -> Result<Vec<u8>, String> {
    let segments = envelope(input)?;
    let mut order = Order::default();
    let mut shipping = false;
    let mut item = false;
    for s in &segments[3..segments.len() - 3] {
        let t = |i| Text(field(s, i));
        match s[0] {
            b"ST" | b"SE" | b"ISA" | b"GS" | b"GE" | b"IEA" => {
                return Err(format!(
                    "Segment {} is not allowed inside the transaction set.",
                    String::from_utf8_lossy(s[0])
                ));
            }
            b"BEG" => {
                if !order.po_number.empty() {
                    return Err("The transaction set has more than one BEG segment.".into());
                }
                order.po_number = t(3);
                if order.po_number.empty() {
                    return Err("BEG03 (purchase order number) is required.".into());
                }
                if !field(s, 5).is_empty() {
                    order.order_date =
                        Some(date(field(s, 5)).ok_or("BEG05 must be a CCYYMMDD date.")?);
                }
            }
            b"N1" => {
                item = false;
                shipping = field(s, 1) == b"ST";
                if shipping {
                    if order.ship_to.is_some() {
                        return Err(
                            "The purchase order has more than one N1*ST ship-to loop.".into()
                        );
                    }
                    order.ship_to = Some(Address {
                        name: t(2),
                        ..Address::default()
                    });
                }
            }
            b"N3" if shipping => order.ship_to.as_mut().unwrap().address = t(1),
            b"N4" if shipping => {
                let ship = order.ship_to.as_mut().unwrap();
                (ship.city, ship.state, ship.postal_code, ship.country) = (t(1), t(2), t(3), t(4));
            }
            b"PO1" => {
                shipping = false;
                if order.line_items.len() == MAX_LINES {
                    return Err(format!(
                        "The purchase order exceeds the simulator limit of {MAX_LINES} line items."
                    ));
                }
                if field(s, 2).is_empty() {
                    return Err("PO102 (quantity) is required on every line item.".into());
                }
                let mut line = Line {
                    line_number: t(1),
                    quantity: t(2),
                    unit_of_measure: t(3),
                    unit_price: t(4),
                    ..Line::default()
                };
                for pair in s.get(6..).unwrap_or_default().as_chunks::<2>().0 {
                    if pair[0] == b"BP" {
                        line.product_id = Text(pair[1])
                    }
                }
                order.line_items.push(line);
                item = true;
            }
            b"PID" if item && field(s, 1) == b"F" => {
                order.line_items.last_mut().unwrap().description = t(5)
            }
            _ => {}
        }
    }
    if order.po_number.empty() {
        return Err("The purchase order has no BEG segment.".into());
    }
    if order.line_items.is_empty() {
        return Err("The purchase order has no PO1 line item.".into());
    }
    let mut out = serde_json::to_vec_pretty(&std::collections::BTreeMap::from([(
        "purchaseOrder",
        order,
    )]))
    .map_err(|e| e.to_string())?;
    out.push(b'\n');
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    // AWS B2BI inbound tutorial example, also used by b2bi_jobs_test.go.
    const ORDER: &str = "ISA*00*          *00*          *ZZ*SENDER         *ZZ*RECEIVER       *230101*1200*U*00401*000000001*0*P*>~\n\
GS*PO*SENDER*RECEIVER*20230101*1200*1*X*004010~\nST*850*0001~\nBEG*00*SA*PO123456**20230101~\nN1*ST*ACME CORPORATION~\n\
N3*123 MAIN STREET~\nN4*ANYTOWN*NY*12345*US~\nPO1*1*10*EA*25.00**BP*WIDGET001*VN*WIDGET-A~\nPID*F****PREMIUM WIDGET~\n\
SE*8*0001~\nGE*1*1~\nIEA*1*000000001~\n";
    #[test]
    fn tutorial_and_alternate_delimiters() {
        let expected = br#"{
  "purchaseOrder": {
    "poNumber": "PO123456",
    "orderDate": "2023-01-01",
    "shipTo": {
      "name": "ACME CORPORATION",
      "address": "123 MAIN STREET",
      "city": "ANYTOWN",
      "state": "NY",
      "postalCode": "12345",
      "country": "US"
    },
    "lineItems": [
      {
        "lineNumber": "1",
        "quantity": "10",
        "unitOfMeasure": "EA",
        "unitPrice": "25.00",
        "productId": "WIDGET001",
        "description": "PREMIUM WIDGET"
      }
    ]
  }
}
"#;
        assert_eq!(transform(ORDER.as_bytes()).unwrap().as_slice(), expected);
        let other = format!("\u{feff}\t {}", ORDER.replace('~', "\n").replace('*', "|"));
        assert_eq!(transform(other.as_bytes()).unwrap().as_slice(), expected);
    }

    #[test]
    fn control_numbers_counts_and_limits() {
        for (from, to, message) in [
            (
                "SE*8*",
                "SE*9*",
                "SE01 does not equal the 8 segments from ST to SE.",
            ),
            (
                "GE*1*1",
                "GE*1*9",
                "GE must close exactly one transaction set with the GS06 control number.",
            ),
            ("**20230101", "**20230229", "BEG05 must be a CCYYMMDD date."),
            (
                "PO1*1*10",
                "PO1*1*",
                "PO102 (quantity) is required on every line item.",
            ),
            (
                "N3*123",
                "N1*ST*123",
                "The purchase order has more than one N1*ST ship-to loop.",
            ),
        ] {
            assert_eq!(
                transform(ORDER.replace(from, to).as_bytes()).unwrap_err(),
                message
            );
        }
        let many = ORDER
            .replace("PO1*", &format!("{}PO1*", "PO1**2~".repeat(200)))
            .replace("SE*8*", "SE*208*");
        assert_eq!(
            transform(many.as_bytes()).unwrap_err(),
            "The purchase order exceeds the simulator limit of 200 line items."
        );
    }

    #[test]
    fn omit_empty_fields_and_keep_last_buyer_part() {
        let order = ORDER
            .replace(
                "PO1*1*10*EA*25.00**BP*WIDGET001*VN*WIDGET-A",
                "PO1**1****BP*first*BP*<last>&",
            )
            .replace("PID*F", "PID*S");
        let result = String::from_utf8(transform(order.as_bytes()).unwrap()).unwrap();
        assert!(result.contains(r#""productId": "\u003clast\u003e\u0026""#));
        assert!(!result.contains("lineNumber") && !result.contains("description"));
    }
}
