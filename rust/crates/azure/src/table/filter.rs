//! Bounded OData expressions. Compare EDM values before projection and paging.
use super::*;
use base64::engine::general_purpose::STANDARD;
use entity::Property;
use std::cmp::Ordering;

const FILTER: Error = input("$filter is not a condition that the service supports.");

pub(super) enum Filter {
    All,
    And(Box<Self>, Box<Self>),
    Or(Box<Self>, Box<Self>),
    Not(Box<Self>),
    Compare(String, String, Property, bool),
}

impl Filter {
    pub(super) fn matches(&self, table: &str, entity: Option<&Entity>) -> Result<bool> {
        let Self::Compare(name, op, constant, reverse) = self else {
            return Ok(match self {
                Self::All => true,
                Self::And(a, b) => a.matches(table, entity)? && b.matches(table, entity)?,
                Self::Or(a, b) => a.matches(table, entity)? || b.matches(table, entity)?,
                Self::Not(a) => !a.matches(table, entity)?,
                Self::Compare(..) => unreachable!(),
            });
        };
        let timestamp;
        let (kind, text) = match (entity, name.as_str()) {
            (None, "TableName") => ("Edm.String", table),
            (None, _) => return Ok(false),
            (Some(e), "PartitionKey") => ("Edm.String", e.partition.as_str()),
            (Some(e), "RowKey") => ("Edm.String", e.row.as_str()),
            (Some(e), "Timestamp") => {
                timestamp = Property::parse(&Value::String(e.time()?), "Edm.DateTime")?;
                ("Edm.DateTime", timestamp.v.as_str())
            }
            (Some(e), _) => {
                let Some(value) = e.props.get(name) else {
                    return Ok(false);
                };
                (value.t.as_str(), value.v.as_str())
            }
        };
        if kind != constant.t {
            return Ok(false);
        }
        let rhs = constant.v.as_str();
        let order = match kind {
            "Edm.Int32" | "Edm.Int64" => text
                .parse::<i64>()
                .map_err(|_| INTERNAL)?
                .cmp(&rhs.parse().map_err(|_| INTERNAL)?),
            "Edm.Double" => {
                let Some(order) = text
                    .parse::<f64>()
                    .map_err(|_| INTERNAL)?
                    .partial_cmp(&rhs.parse().map_err(|_| INTERNAL)?)
                else {
                    return Ok(false);
                };
                order
            }
            "Edm.Binary" => STANDARD
                .decode(text)
                .map_err(|_| INTERNAL)?
                .cmp(&STANDARD.decode(rhs).map_err(|_| INTERNAL)?),
            _ => text.cmp(rhs),
        };
        let order = if *reverse { order.reverse() } else { order };
        Ok(match op.as_str() {
            "eq" => order == Ordering::Equal,
            "ne" => order != Ordering::Equal,
            "lt" => order.is_lt(),
            "gt" => order.is_gt(),
            "le" => order.is_le(),
            "ge" => order.is_ge(),
            _ => return Err(FILTER),
        })
    }
}
pub(super) fn parse(q: &Query) -> Result<Filter> {
    let Some(raw) = q.get("$filter") else {
        return Ok(Filter::All);
    };
    if raw.len() > 32768 {
        return Err(input("$filter is too long."));
    }
    if raw.trim().is_empty() {
        return Ok(Filter::All);
    }
    let mut parser = Parser {
        rest: raw,
        next: "",
        comparisons: 0,
    };
    parser.take()?;
    let f = parser.either(0)?;
    if !parser.next.is_empty() {
        return Err(FILTER);
    }
    Ok(f)
}

struct Parser<'a> {
    rest: &'a str,
    next: &'a str,
    comparisons: u8,
}
impl<'a> Parser<'a> {
    fn take(&mut self) -> Result<&'a str> {
        static WORD: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^(?:[()]|[A-Za-z]*'(?:[^']|'')*'|[^ \t\r\n\x0c()']+)").unwrap()
        });
        let old = self.next;
        self.rest = self.rest.trim_start_matches([' ', '\t', '\r', '\n']);
        self.next = if self.rest.is_empty() {
            ""
        } else {
            WORD.find(self.rest).ok_or(FILTER)?.as_str()
        };
        self.rest = &self.rest[self.next.len()..];
        Ok(old)
    }
    fn either(&mut self, depth: u8) -> Result<Filter> {
        let mut f = self.both(depth)?;
        while self.next == "or" {
            self.take()?;
            f = Filter::Or(Box::new(f), Box::new(self.both(depth)?));
        }
        Ok(f)
    }
    fn both(&mut self, depth: u8) -> Result<Filter> {
        let mut f = self.term(depth)?;
        while self.next == "and" {
            self.take()?;
            f = Filter::And(Box::new(f), Box::new(self.term(depth)?));
        }
        Ok(f)
    }
    fn term(&mut self, depth: u8) -> Result<Filter> {
        if depth > 32 {
            return Err(FILTER);
        }
        match self.next {
            "not" => {
                self.take()?;
                return Ok(Filter::Not(Box::new(self.term(depth + 1)?)));
            }
            "(" => {
                self.take()?;
                let f = self.either(depth + 1)?;
                if self.take()? != ")" {
                    return Err(FILTER);
                }
                return Ok(f);
            }
            _ => {}
        }
        self.comparisons += 1;
        if self.comparisons > 15 {
            return Err(input("$filter has more than 15 comparisons."));
        }
        let a = operand(self.take()?)?;
        if !matches!(self.next, "eq" | "ne" | "lt" | "le" | "gt" | "ge") {
            let Operand::Name(name) = a else {
                return Err(FILTER);
            };
            return Ok(Filter::Compare(
                name,
                "eq".into(),
                Property::parse(&Value::Bool(true), "")?,
                false,
            ));
        }
        let op = self.take()?.to_owned();
        match (a, operand(self.take()?)?) {
            (Operand::Name(name), Operand::Literal(v)) => Ok(Filter::Compare(name, op, v, false)),
            (Operand::Literal(v), Operand::Name(name)) => Ok(Filter::Compare(name, op, v, true)),
            _ => Err(FILTER),
        }
    }
}
enum Operand {
    Name(String),
    Literal(Property),
}
fn operand(s: &str) -> Result<Operand> {
    static NUMBER: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^-?[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$").unwrap());
    if !s.contains('\'')
        && s.len() > 64
        && (NUMBER.is_match(s) || s.strip_suffix('L').is_some_and(|v| NUMBER.is_match(v)))
    {
        return Err(FILTER);
    }
    let (value, kind) = if let Some((prefix, quoted)) = s.split_once('\'') {
        let mut v = quoted.strip_suffix('\'').ok_or(FILTER)?.replace("''", "'");
        let kind = match prefix {
            "" => "Edm.String",
            "datetime" => "Edm.DateTime",
            "guid" => "Edm.Guid",
            "binary" | "X" => {
                if v.len() % 2 != 0 || !v.bytes().all(|b| b.is_ascii_hexdigit()) {
                    return Err(FILTER);
                }
                let bytes = (0..v.len())
                    .step_by(2)
                    .map(|i| u8::from_str_radix(&v[i..i + 2], 16).map_err(|_| FILTER))
                    .collect::<Result<Vec<_>>>()?;
                v = STANDARD.encode(bytes);
                "Edm.Binary"
            }
            _ => return Err(FILTER),
        };
        (Value::String(v), kind)
    } else if matches!(s, "true" | "false") {
        (Value::Bool(s == "true"), "")
    } else if let Some(n) = s.strip_suffix('L').filter(|v| NUMBER.is_match(v)) {
        (Value::String(n.to_owned()), "Edm.Int64")
    } else if NUMBER.is_match(s) {
        if s.contains(['.', 'e', 'E']) {
            let n = s.parse::<f64>().map_err(|_| FILTER)?;
            (Value::from(n), "Edm.Double")
        } else {
            (
                Value::from(s.parse::<i32>().map_err(|_| FILTER)?),
                "Edm.Int32",
            )
        }
    } else {
        valid_name(s)?;
        return Ok(Operand::Name(s.to_owned()));
    };
    Ok(Operand::Literal(Property::parse(&value, kind)?))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn boolean_precedence_typed_comparisons_and_parser_limits() {
        let entity=Entity::parse(br#"{"PartitionKey":"p","RowKey":"1","Flag":true,"Count":"42","Count@odata.type":"Edm.Int64"}"#,None).unwrap();
        let test = |text: &str| {
            parse(&Query::from([("$filter".into(), text.into())]))
                .and_then(|f| f.matches("Items", Some(&entity)))
        };
        assert!(test("Flag or not Flag and Count eq 42").unwrap());
        assert!(test("not (Count ne 42L or Missing ne 'x')").unwrap());
        assert!(!test("Count ne 1").unwrap());
        assert!(test(&["Flag"; 15].join(" and ")).unwrap());
        assert!(test(&["Flag"; 16].join(" and ")).is_err());
        assert!(test(&("not ".repeat(32) + "Flag")).unwrap());
        assert!(test(&("not ".repeat(33) + "Flag")).is_err());
        assert!(test(&" ".repeat(32769)).is_err());
        assert!(test("Count add 1 eq 42").is_err());
    }
}
