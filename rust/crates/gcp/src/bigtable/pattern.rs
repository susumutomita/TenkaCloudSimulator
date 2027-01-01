//! Regular expressions in filters. Bytes are Latin-1 characters for them, as in
//! Bigtable.
use regex::{Regex, RegexBuilder};
use regex_syntax::hir::{Class, ClassUnicode, ClassUnicodeRange, HirKind};
use tenka_sim_rules::gcp::{bigtable::filter, re2};

/// The most instructions of an expression.
const MAX_PROGRAM: u64 = 1000;
/// The most levels of repetitions, sequences and alternatives inside each
/// other. More of them could use up the stack.
const MAX_LEVELS: u32 = 100;

pub struct Pattern {
    expression: Regex,
    cost: u64,
}

fn latin(text: &[u8]) -> String {
    text.iter().map(|b| char::from(*b)).collect()
}

/// The scripts that Go finds by their names. It has no codes for them and does
/// not find a name of several words.
const SCRIPTS: &str = " adlam ahom arabic armenian avestan balinese bamum batak bengali bhaiksuki bopomofo brahmi braille buginese buhid carian chakma cham cherokee chorasmian common coptic cuneiform cypriot cyrillic deseret devanagari dogra duployan elbasan elymaic ethiopic georgian glagolitic gothic grantha greek gujarati gurmukhi han hangul hanunoo hatran hebrew hiragana inherited javanese kaithi kannada katakana kawi kharoshthi khmer khojki khudawadi lao latin lepcha limbu lisu lycian lydian mahajani makasar malayalam mandaic manichaean marchen medefaidrin miao modi mongolian mro multani myanmar nabataean nandinagari newa nko nushu ogham oriya osage osmanya palmyrene phoenician rejang runic samaritan saurashtra sharada shavian siddham sinhala sogdian soyombo sundanese syriac tagalog tagbanwa takri tamil tangsa tangut telugu thaana thai tibetan tifinagh tirhuta toto ugaritic vai vithkuqi wancho yezidi yi ";

const UNICODE: re2::Unicode = re2::Unicode { class, fold };

/// The characters of a category or a script with the name.
fn class(name: &str) -> Option<Vec<re2::Range>> {
    let name = name.replace(['_', '-', ' '], "").to_ascii_lowercase();
    // The regex crate passes over "is".
    if name.starts_with("is") || !name.bytes().all(|b| b.is_ascii_alphabetic()) {
        return None;
    }
    if name == "cs" || name == "surrogate" {
        return Some(vec![(0xd800, 0xdfff)]);
    }
    let script = SCRIPTS.contains(&format!(" {name} "));
    let property = if script { "sc" } else { "gc" };
    let hir = regex_syntax::parse(&format!("\\p{{{property}={name}}}")).ok()?;
    match hir.kind() {
        HirKind::Class(Class::Unicode(class)) => Some(ranges(class)),
        // A class of one character.
        HirKind::Literal(one) => {
            let c = std::str::from_utf8(&one.0).ok()?.chars().next()?;
            Some(vec![(c.into(), c.into())])
        }
        _ => None,
    }
}

fn ranges(class: &ClassUnicode) -> Vec<re2::Range> {
    let pairs = class.iter().map(|r| (r.start().into(), r.end().into()));
    pairs.collect()
}

/// Adds the other cases of characters. A surrogate has none.
fn fold(given: &[re2::Range]) -> Vec<re2::Range> {
    let valid = given.iter().filter_map(|(low, high)| {
        let low = char::from_u32(*low).or((*low < 0xe000).then_some('\u{e000}'))?;
        let high = char::from_u32(*high).or((*high > 0xd7ff).then_some('\u{d7ff}'))?;
        (low <= high).then(|| ClassUnicodeRange::new(low, high))
    });
    let mut class = ClassUnicode::new(valid);
    class.case_fold_simple();
    ranges(&class)
}

/// Reads an expression. None means that it is not valid.
fn read(text: &[u8]) -> Option<re2::Expression> {
    re2::read(&latin(text), UNICODE)
}

fn refusal(text: &[u8], why: &str) -> String {
    let text = tenka_sim_rules::gcp::rest::quoted_bytes(text, 64);
    format!("The regular expression {text} {why}")
}

/// Why an expression is refused.
pub fn check(text: &[u8]) -> Result<(), String> {
    match read(text) {
        None => Err(refusal(
            text,
            "is not valid or not supported by the simulator.",
        )),
        Some(found) if found.cost > MAX_PROGRAM || found.levels > MAX_LEVELS => Err(refusal(
            text,
            "is too large for the simulator. Use smaller repetitions.",
        )),
        Some(_) => Ok(()),
    }
}

impl Pattern {
    /// The expression of a text that was checked before.
    pub fn new(text: &[u8]) -> Result<Self, String> {
        let found = read(text).ok_or("the expression was not checked")?;
        let expression = RegexBuilder::new(&format!("\\A(?:{})\\z", found.text))
            // A group is a level of its own there.
            .nest_limit(4 * MAX_LEVELS)
            .build()
            .map_err(|error| error.to_string())?;
        Ok(Self {
            expression,
            cost: found.cost,
        })
    }
}

impl filter::Pattern for Pattern {
    fn cost(&self) -> u64 {
        self.cost
    }
    fn matches(&self, text: &[u8]) -> bool {
        self.expression.is_match(&latin(text))
    }
}
