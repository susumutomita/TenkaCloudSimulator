//! Limits and language set follow internal/aws/catalog/polly_lexicons.go.
use super::{Attributes, Error, Result};
use roxmltree::Document;
const NS: &str = "http://www.w3.org/2005/01/pronunciation-lexicon";
const XML: &str = "http://www.w3.org/XML/1998/namespace";
const LANGUAGES: &str = "en arb cmn-CN cy-GB da-DK de-DE en-AU en-GB en-GB-WLS en-IN en-US es-ES es-MX es-US fr-CA fr-FR is-IS it-IT ja-JP hi-IN ko-KR nb-NO nl-NL pl-PL pt-BR pt-PT ro-RO ru-RU sv-SE tr-TR en-NZ en-ZA ca-ES de-AT yue-CN ar-AE fi-FI en-IE nl-BE fr-BE cs-CZ de-CH en-SG";

fn invalid(message: impl Into<String>) -> Error {
    Error::Rejected("InvalidLexiconException", message.into())
}
fn alphabet(value: &str, message: &str) -> Result<()> {
    if !matches!(value, "ipa" | "x-sampa") {
        return Err(Error::Rejected(
            "UnsupportedPlsAlphabetException",
            message.into(),
        ));
    }
    Ok(())
}

pub(super) fn parse(content: &str, modified_ms: i64) -> Result<Attributes> {
    let size = content.chars().count();
    if size > 40000 {
        return Err(Error::Rejected(
            "LexiconSizeExceededException",
            "A lexicon may hold at most 40000 characters.".into(),
        ));
    }
    let doc = Document::parse(content.strip_prefix('\u{feff}').unwrap_or(content)).map_err(
        |e| match e {
            roxmltree::Error::NoRootNode => invalid("Content is not a PLS lexicon document."),
            _ => invalid("Content is not a well-formed XML document."),
        },
    )?;
    let root = doc.root_element();
    if !root.has_tag_name((NS, "lexicon")) {
        return Err(invalid(format!(
            "The root element must be a lexicon in the {NS} namespace."
        )));
    }
    if root.attribute("version") != Some("1.0") {
        return Err(invalid("The lexicon element requires version=\"1.0\"."));
    }
    let language = root
        .attribute((XML, "lang"))
        .ok_or_else(|| invalid("The lexicon element requires xml:lang."))?;
    let scheme = root.attribute("alphabet").unwrap_or_default();
    alphabet(scheme, "The lexicon alphabet must be ipa or x-sampa.")?;
    if !LANGUAGES.split_ascii_whitespace().any(|s| s == language) {
        return Err(Error::Rejected(
            "UnsupportedPlsLanguageException",
            "The lexicon xml:lang is not an Amazon Polly language code.".into(),
        ));
    }
    let mut lexemes = 0;
    for entry in root.children().filter(|n| n.has_tag_name((NS, "lexeme"))) {
        lexemes += 1;
        let mut grapheme = false;
        let mut pronunciation = false;
        for child in entry
            .children()
            .filter(|n| n.tag_name().namespace() == Some(NS))
        {
            match child.tag_name().name() {
                "grapheme" => grapheme = true,
                kind @ ("alias" | "phoneme") => {
                    pronunciation = true;
                    if kind == "phoneme"
                        && let Some(value) = child.attribute("alphabet")
                    {
                        alphabet(value, "A phoneme alphabet must be ipa or x-sampa.")?;
                    }
                    if child.children().any(|n| n.is_element()) {
                        return Err(invalid(format!("A {kind} element holds text only.")));
                    }
                    let length = child
                        .children()
                        .filter(|n| n.is_text())
                        .filter_map(|n| n.text())
                        .map(|s| s.chars().count())
                        .sum::<usize>();
                    if length > 100 {
                        return Err(Error::Rejected(
                            "MaxLexemeLengthExceededException",
                            "A phoneme or alias is limited to 100 characters.".into(),
                        ));
                    }
                }
                _ => (),
            }
        }
        if !grapheme || !pronunciation {
            return Err(invalid(
                "Every lexeme needs at least one grapheme and one phoneme or alias.",
            ));
        }
    }
    Ok(Attributes {
        alphabet: scheme.into(),
        language: language.into(),
        lexemes,
        size: size as i64,
        modified_ms,
    })
}
