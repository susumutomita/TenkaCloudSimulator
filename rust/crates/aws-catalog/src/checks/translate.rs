//! Derive Translate terminology metadata from the decoded inline file.
//! The catalog adapter supplies shape-checked inputs. On success it replaces
//! TerminologyData and MergeStrategy with these properties before the put.
const FORMAT: &str = "The simulator imports only UNI-directional CSV or TSV terminology files.";
const ROWS: &str =
    "The terminology file needs a header row of language codes and at least one term row.";
const HEADER: &str = "The terminology header must list language codes.";

#[derive(Debug, PartialEq, Eq)]
pub(super) struct Properties<'a> {
    pub source_language_code: &'a str,
    pub target_language_codes: Vec<&'a str>,
    pub term_count: usize,
    pub skipped_term_count: usize,
    pub size_bytes: usize,
    pub format: &'a str,
    pub directionality: &'static str,
}

/// Failures map to InvalidParameterValueException. Check all record widths
/// before language codes to preserve the Go reader's error order.
pub(super) fn terminology_file<'a>(
    file: &'a [u8],
    format: &'a str,
    directionality: &str,
) -> Result<Properties<'a>, &'static str> {
    if format == "TMX" || directionality == "MULTI" {
        return Err(FORMAT);
    }
    let separator = if format == "TSV" { b'\t' } else { b',' };
    let (header, term_count) = scan(file, separator).ok_or(ROWS)?;
    let mut codes = header.into_iter().map(language);
    Ok(Properties {
        source_language_code: codes.next().flatten().ok_or(HEADER)?,
        target_language_codes: codes.collect::<Option<Vec<_>>>().ok_or(HEADER)?,
        term_count,
        skipped_term_count: 0,
        size_bytes: file.len(),
        format,
        directionality: "UNI",
    })
}

fn language(bytes: &[u8]) -> Option<&str> {
    let code = std::str::from_utf8(bytes).ok()?.trim();
    let base = if let Some((base, suffix)) = code.split_once('-') {
        if !(2..=4).contains(&suffix.len()) || !suffix.bytes().all(|b| b.is_ascii_alphabetic()) {
            return None;
        }
        base
    } else {
        code
    };
    ((2..=3).contains(&base.len()) && base.bytes().all(|b| b.is_ascii_lowercase())).then_some(code)
}

// As with encoding/csv.ReadAll, verify every row's quoting and width
// before interpreting any header field. Content outside the header is opaque.
fn scan(file: &[u8], sep: u8) -> Option<(Vec<&[u8]>, usize)> {
    let mut rest = file.strip_suffix(b"\r").unwrap_or(file);
    let mut header = Vec::new();
    let mut rows = 0;
    while !rest.is_empty() {
        if let Some(next) = newline(rest) {
            rest = next;
            continue;
        }
        let mut count = 0;
        loop {
            let (field, tail) = parse_field(rest, sep)?;
            if rows == 0 {
                header.push(field);
            }
            count += 1;
            if let Some(next) = tail.strip_prefix(&[sep]) {
                rest = next;
                continue;
            }
            rest = if tail.is_empty() {
                tail
            } else {
                newline(tail)?
            };
            break;
        }
        if count != header.len() {
            return None;
        }
        rows += 1;
    }
    if rows < 2 || header.len() < 2 {
        return None;
    }
    Some((header, rows - 1))
}

fn newline(bytes: &[u8]) -> Option<&[u8]> {
    bytes
        .strip_prefix(b"\r\n")
        .or_else(|| bytes.strip_prefix(b"\n"))
}

fn parse_field(bytes: &[u8], sep: u8) -> Option<(&[u8], &[u8])> {
    if let Some(inner) = bytes.strip_prefix(b"\"") {
        // Doubled quotes are valid inside a field. We need not unescape them:
        // even one literal quote makes a language code invalid.
        let mut pos = 0;
        loop {
            pos += inner[pos..].iter().position(|&b| b == b'"')?;
            if inner.get(pos + 1) != Some(&b'"') {
                return Some((&inner[..pos], &inner[pos + 1..]));
            }
            pos += 2;
        }
    }
    let end = bytes
        .iter()
        .position(|&b| b == sep || b == b'\n')
        .unwrap_or(bytes.len());
    let (field, tail) = bytes.split_at(end);
    (!field.contains(&b'"')).then_some((field, tail))
}
