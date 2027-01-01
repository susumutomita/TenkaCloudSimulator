//! Records of comma separated text, as the importers of the services read them:
//! empty lines are skipped, every record has as many fields as the first one,
//! and a quotation mark stands only around a field.
use std::fmt;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Reason {
    /// A quotation mark inside a field without quotation marks.
    Bare,
    /// A quoted field that does not end, or that text follows.
    Quote,
    /// Not as many fields as the first record.
    Fields,
}

/// Where a record is malformed. Lines and columns count from 1, and columns
/// count bytes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Error {
    pub start: usize,
    pub line: usize,
    pub column: usize,
    pub reason: Reason,
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let Self {
            start,
            line,
            column,
            reason,
        } = self;
        let reason = match reason {
            Reason::Fields => return write!(f, "record on line {line}: wrong number of fields"),
            Reason::Bare => "bare \" in non-quoted field",
            Reason::Quote => "extraneous or missing \" in quoted-field",
        };
        if start != line {
            write!(f, "record on line {start}; ")?;
        }
        write!(f, "parse error on line {line}, column {column}: {reason}")
    }
}
impl std::error::Error for Error {}

/// The records of a text, in order.
pub struct Reader<'a> {
    rest: &'a str,
    comma: char,
    line: usize,
    fields: Option<usize>,
}
impl<'a> Reader<'a> {
    pub fn new(text: &'a str, comma: char) -> Self {
        Self {
            rest: text,
            comma,
            line: 0,
            fields: None,
        }
    }

    /// Take records of any number of fields.
    pub fn ragged(mut self) -> Self {
        self.fields = Some(0);
        self
    }

    /// The next line without its end, and whether it has one.
    fn line(&mut self) -> Option<(&'a str, bool)> {
        if self.rest.is_empty() {
            return None;
        }
        self.line += 1;
        let (line, ended) = match self.rest.split_once('\n') {
            Some((line, rest)) => {
                self.rest = rest;
                (line, true)
            }
            None => (std::mem::take(&mut self.rest), false),
        };
        Some((line.strip_suffix('\r').unwrap_or(line), ended))
    }

    fn record(&mut self) -> Option<Result<Vec<String>, Error>> {
        let (mut line, mut ended) = self.line()?;
        while line.is_empty() {
            (line, ended) = self.line()?;
        }
        let start = self.line;
        let error = |line, column, reason| {
            Some(Err(Error {
                start,
                line,
                column,
                reason,
            }))
        };
        let mut fields = Vec::new();
        let mut column = 1;
        'fields: loop {
            let Some(quoted) = line.strip_prefix('"') else {
                let (field, rest) = match line.split_once(self.comma) {
                    Some((field, rest)) => (field, Some(rest)),
                    None => (line, None),
                };
                if let Some(at) = field.find('"') {
                    return error(self.line, column + at, Reason::Bare);
                }
                fields.push(field.to_owned());
                let Some(rest) = rest else { break };
                column += field.len() + self.comma.len_utf8();
                line = rest;
                continue;
            };
            (line, column) = (quoted, column + 1);
            let mut field = String::new();
            loop {
                if let Some((part, rest)) = line.split_once('"') {
                    field.push_str(part);
                    column += part.len() + 1;
                    line = rest;
                    if let Some(rest) = line.strip_prefix('"') {
                        field.push('"');
                        (line, column) = (rest, column + 1);
                    } else if let Some(rest) = line.strip_prefix(self.comma) {
                        fields.push(field);
                        (line, column) = (rest, column + self.comma.len_utf8());
                        continue 'fields;
                    } else if line.is_empty() {
                        fields.push(field);
                        break 'fields;
                    } else {
                        return error(self.line, column - 1, Reason::Quote);
                    }
                    continue;
                }
                // The field goes on in the next line.
                field.push_str(line);
                column += line.len();
                if ended {
                    field.push('\n');
                    column += 1;
                }
                let at = self.line;
                match self.line() {
                    Some(next) if next != ("", false) => ((line, ended), column) = (next, 1),
                    _ => return error(at, column, Reason::Quote),
                }
            }
        }
        let expected = *self.fields.get_or_insert(fields.len());
        if expected > 0 && fields.len() != expected {
            return error(start, 1, Reason::Fields);
        }
        Some(Ok(fields))
    }
}
impl Iterator for Reader<'_> {
    type Item = Result<Vec<String>, Error>;

    fn next(&mut self) -> Option<Self::Item> {
        self.record()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn read(text: &str) -> Vec<Result<Vec<String>, String>> {
        Reader::new(text, ',')
            .map(|record| record.map_err(|error| error.to_string()))
            .collect()
    }

    #[test]
    fn records_keep_what_quotation_marks_hold() {
        let record = |fields: &[&str]| Ok(fields.iter().map(|&f| f.into()).collect());
        assert_eq!(
            read("a,b\r\n\n\r\n\"x,\"\"y\"\"\",\"1\r\n2\"\n,\r"),
            [
                record(&["a", "b"]),
                record(&["x,\"y\"", "1\n2"]),
                record(&["", ""])
            ]
        );
        assert_eq!(read("\n\n"), []);
    }

    #[test]
    fn a_malformed_record_names_its_place() {
        for (text, message) in [
            (
                "a\"b",
                "parse error on line 1, column 2: bare \" in non-quoted field",
            ),
            (
                "a,\"b\"c",
                "parse error on line 1, column 5: extraneous or missing \" in quoted-field",
            ),
            (
                "\"a\nb",
                "record on line 1; parse error on line 2, column 2: extraneous or missing \" in quoted-field",
            ),
            (
                "\"a\n",
                "parse error on line 1, column 4: extraneous or missing \" in quoted-field",
            ),
        ] {
            assert_eq!(read(text), [Err(message.into())], "{text}");
        }
        assert_eq!(
            read("a,b\n\nc\nd,e").split_at(1).1,
            [
                Err("record on line 3: wrong number of fields".into()),
                Ok(vec!["d".into(), "e".into()])
            ]
        );
    }
}
