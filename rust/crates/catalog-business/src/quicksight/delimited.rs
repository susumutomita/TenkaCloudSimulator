//! Delimited text as the reference reads it: blank lines are skipped, a
//! quoted field may span lines and a stray quote refuses the whole file.

/// The records of a UTF-8 text. Each is the number of characters per field.
pub(super) struct Records<'a> {
    rest: &'a str,
    separator: char,
    line: usize,
}

impl<'a> Records<'a> {
    pub(super) fn new(text: &'a str, separator: char) -> Self {
        Self {
            rest: text,
            separator,
            line: 0,
        }
    }

    /// The next line with its end as one `\n`. The last line has no end, and a
    /// carriage return closing the text does not belong to it.
    fn advance(&mut self) -> Option<(&'a str, bool)> {
        if self.rest.is_empty() {
            return None;
        }
        self.line += 1;
        let Some((line, rest)) = self.rest.split_once('\n') else {
            let line = std::mem::take(&mut self.rest);
            return Some((line.strip_suffix('\r').unwrap_or(line), false));
        };
        self.rest = rest;
        Some((line.strip_suffix('\r').unwrap_or(line), true))
    }

    fn record(&mut self, first: &'a str, ended: bool) -> Result<Vec<usize>, String> {
        let start = self.line;
        let fault = |line: usize, column: usize, what: &str| {
            let record = if line == start {
                String::new()
            } else {
                format!("record on line {start}; ")
            };
            format!("{record}parse error on line {line}, column {column}: {what}")
        };
        let bare = "bare \" in non-quoted-field";
        let extra = "extraneous or missing \" in quoted-field";
        let (mut line, mut ended) = (first, ended);
        // Columns count bytes from one.
        let mut column = 1;
        let mut fields = Vec::new();
        loop {
            let Some(mut quoted) = line.strip_prefix('"') else {
                let (field, rest) = match line.split_once(self.separator) {
                    Some((field, rest)) => (field, Some(rest)),
                    None => (line, None),
                };
                if let Some(at) = field.find('"') {
                    return Err(fault(self.line, column + at, bare));
                }
                fields.push(field.chars().count());
                let Some(rest) = rest else {
                    return Ok(fields);
                };
                column += line.len() - rest.len();
                line = rest;
                continue;
            };
            column += 1;
            let mut length = 0;
            loop {
                let Some((part, rest)) = quoted.split_once('"') else {
                    length += quoted.chars().count() + usize::from(ended);
                    column += quoted.len() + usize::from(ended);
                    let at = (self.line, column);
                    let Some(next) = ended.then(|| self.advance()).flatten() else {
                        return Err(fault(at.0, at.1, extra));
                    };
                    if next == ("", false) {
                        return Err(fault(at.0, at.1, extra));
                    }
                    (quoted, ended) = next;
                    column = 1;
                    continue;
                };
                length += part.chars().count();
                column += part.len() + 1;
                if let Some(more) = rest.strip_prefix('"') {
                    length += 1;
                    column += 1;
                    quoted = more;
                } else if let Some(more) = rest.strip_prefix(self.separator) {
                    column += self.separator.len_utf8();
                    fields.push(length);
                    line = more;
                    break;
                } else if rest.is_empty() {
                    fields.push(length);
                    return Ok(fields);
                } else {
                    return Err(fault(self.line, column - 1, extra));
                }
            }
        }
    }
}

impl Iterator for Records<'_> {
    type Item = Result<Vec<usize>, String>;

    fn next(&mut self) -> Option<Self::Item> {
        loop {
            let (line, ended) = self.advance()?;
            if !line.is_empty() {
                return Some(self.record(line, ended));
            }
        }
    }
}
