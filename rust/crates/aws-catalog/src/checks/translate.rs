//! Translate imports only the derived properties of inline terminology files.
//! The blob has already been validated and encoded by Canonical::stored.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
};
use base64::{Engine, engine::general_purpose::STANDARD};

const FORMAT: &str = "The simulator imports only UNI-directional CSV or TSV terminology files.";
const ROWS: &str =
    "The terminology file needs a header row of language codes and at least one term row.";
const HEADER: &str = "The terminology header must list language codes.";

fn text(value: Option<&Raw>) -> &str {
    match value {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

pub(super) fn terminology_file(input: &mut Fields) -> Result<(), Fault> {
    let Some(Raw::Object(data)) = input.get("TerminologyData") else {
        return Err(Fault::invalid(ROWS));
    };
    let format = text(data.get("Format"));
    if format == "TMX" || text(data.get("Directionality")) == "MULTI" {
        return Err(Fault::invalid(FORMAT));
    }
    let file = STANDARD
        .decode(text(data.get("File")))
        .map_err(|_| Fault::invalid(ROWS))?;
    let separator = if format == "TSV" { b'\t' } else { b',' };
    let (header, terms) = scan(&file, separator).ok_or_else(|| Fault::invalid(ROWS))?;
    let mut codes = header.into_iter().map(language);
    let source = codes
        .next()
        .flatten()
        .ok_or_else(|| Fault::invalid(HEADER))?;
    let targets = codes
        .collect::<Option<Vec<_>>>()
        .ok_or_else(|| Fault::invalid(HEADER))?;
    let format = Raw::String(format.into());
    input.remove("TerminologyData");
    input.remove("MergeStrategy");
    input.extend([
        ("SourceLanguageCode".into(), source),
        ("TargetLanguageCodes".into(), Raw::Array(targets)),
        ("TermCount".into(), Raw::Number(terms.to_string())),
        ("SkippedTermCount".into(), Raw::Number("0".into())),
        ("SizeBytes".into(), Raw::Number(file.len().to_string())),
        ("Format".into(), format),
        ("Directionality".into(), Raw::String("UNI".into())),
    ]);
    Ok(())
}

fn language(bytes: &[u8]) -> Option<Raw> {
    let code = std::str::from_utf8(bytes).ok()?.trim();
    let base = if let Some((base, suffix)) = code.split_once('-') {
        if !(2..=4).contains(&suffix.len()) || !suffix.bytes().all(|b| b.is_ascii_alphabetic()) {
            return None;
        }
        base
    } else {
        code
    };
    ((2..=3).contains(&base.len()) && base.bytes().all(|b| b.is_ascii_lowercase()))
        .then(|| Raw::String(code.to_owned()))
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

pub(super) fn parallel_data_source(input: &Fields) -> Result<(), Fault> {
    if let Some(Raw::Object(config)) = input.get("ParallelDataConfig")
        && config.contains_key("S3Uri")
        && !matches!(config.get("Format"), None | Some(Raw::Null))
    {
        return Ok(());
    }
    Err(Fault::invalid("ParallelDataConfig needs S3Uri and Format."))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn input(bytes: &[u8], format: &str, direction: &str) -> Fields {
        let data = Fields::from([
            ("File".into(), Raw::String(STANDARD.encode(bytes))),
            ("Format".into(), Raw::String(format.into())),
            ("Directionality".into(), Raw::String(direction.into())),
        ]);
        Fields::from([
            ("Name".into(), Raw::String("terms".into())),
            ("MergeStrategy".into(), Raw::String("OVERWRITE".into())),
            ("TerminologyData".into(), Raw::Object(data)),
        ])
    }

    #[test]
    fn properties_omit_the_file_and_count_records_not_lines() {
        let bytes = concat!(
            "\r\n\" en-US \",ja, zh-Hant\r\n",
            "\"one, two\",\"a\"\"b\",三\r\n\r\n",
            "\"two\nlines\",,last\r",
        )
        .as_bytes();
        let mut fields = input(bytes, "CSV", "UNI");
        terminology_file(&mut fields).unwrap();
        let mut expected = crate::raw::json_object(
            br#"{
            "Name":"terms",
            "SourceLanguageCode":"en-US",
            "TargetLanguageCodes":["ja","zh-Hant"],
            "TermCount":2,
            "SkippedTermCount":0,
            "Format":"CSV",
            "Directionality":"UNI"
        }"#,
        )
        .unwrap();
        expected.insert("SizeBytes".into(), Raw::Number(bytes.len().to_string()));
        assert_eq!(fields, expected);
    }

    #[test]
    fn tsv_ignores_empty_lines_and_allows_binary_terms() {
        let mut fields = input(b"de\tes\n\nHallo\tHola\nfoo,bar\t\xff", "TSV", "UNI");
        terminology_file(&mut fields).unwrap();
        assert_eq!(fields["TermCount"], Raw::Number("2".into()));
        assert_eq!(fields["Format"], Raw::String("TSV".into()));
        assert_eq!(fields["SourceLanguageCode"], Raw::String("de".into()));
    }

    #[test]
    fn validation_order_is_format_then_complete_file_then_header() {
        for (bytes, format, direction, reason) in [
            ("<tmx/>", "TMX", "UNI", FORMAT),
            ("", "CSV", "MULTI", FORMAT),
            ("en,ja\n", "CSV", "UNI", ROWS),
            ("en\nterm\n", "CSV", "UNI", ROWS),
            ("English,Japanese\na,b,c", "CSV", "UNI", ROWS),
            ("en,ja\n\"incomplete,b", "CSV", "UNI", ROWS),
            ("en,ja\na,\"b\" ", "CSV", "UNI", ROWS),
            ("en,ja\na,b\"", "CSV", "UNI", ROWS),
            ("en,ja\na,b\n ", "CSV", "UNI", ROWS),
            ("English,Japanese\na,b", "CSV", "UNI", HEADER),
            ("en-J,fr\na,b", "CSV", "UNI", HEADER),
            ("EN,ja\na,b", "CSV", "UNI", HEADER),
            ("en,fr-123\na,b", "CSV", "UNI", HEADER),
        ] {
            let mut fields = input(bytes.as_bytes(), format, direction);
            let original = fields.clone();
            assert_eq!(
                terminology_file(&mut fields),
                Err(Fault::invalid(reason)),
                "{bytes:?}"
            );
            assert_eq!(fields, original);
        }
    }

    #[test]
    fn parallel_data_checks_only_location_presence_and_non_null_format() {
        for raw in [
            r#"{}"#,
            r#"{"ParallelDataConfig":{"Format":"CSV"}}"#,
            r#"{"ParallelDataConfig":{"S3Uri":"s3://bucket/terms","Format":null}}"#,
        ] {
            let fields = crate::raw::json_object(raw.as_bytes()).unwrap();
            assert_eq!(
                parallel_data_source(&fields),
                Err(Fault::invalid("ParallelDataConfig needs S3Uri and Format."))
            );
        }
        for raw in [
            r#"{"ParallelDataConfig":{"S3Uri":"s3://bucket/terms","Format":"CSV"}}"#,
            r#"{"ParallelDataConfig":{"S3Uri":null,"Format":"CSV"}}"#,
        ] {
            let fields = crate::raw::json_object(raw.as_bytes()).unwrap();
            parallel_data_source(&fields).unwrap();
        }
    }
}
