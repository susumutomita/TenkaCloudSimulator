//! Text as the search and the chat see it: words, passages and the part of a
//! passage that fits into a prompt.
use regex::Regex;
use std::{collections::HashSet, sync::LazyLock};

/// The longest passage in characters. The official member takes 2048.
const PASSAGE: usize = 1000;

/// Runs of letters and digits, apart from those of Japanese and Chinese
/// characters, which are written without spaces.
static RUNS: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"[[\p{L}\p{Nd}]&&[\p{Han}\p{Hiragana}\p{Katakana}ー]]+|[[\p{L}\p{Nd}]--[\p{Han}\p{Hiragana}\p{Katakana}ー]]+",
    )
    .unwrap()
});
static UNSPACED: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^[\p{Han}\p{Hiragana}\p{Katakana}ー]").unwrap());

/// Each character alone, as the reference lowers it.
fn lower(text: &str) -> String {
    text.chars()
        .filter_map(|c| c.to_lowercase().next())
        .collect()
}

/// Visit the lowercased words of text. An unspaced run counts as its
/// overlapping pairs. There is no stemming and no stop word list.
pub fn terms(text: &str, mut visit: impl FnMut(&str)) {
    let text = lower(text);
    for run in RUNS.find_iter(&text) {
        let word = run.as_str();
        if word.starts_with(|c: char| c.is_ascii()) || !UNSPACED.is_match(word) {
            visit(word);
            continue;
        }
        let mut starts = word.char_indices().map(|(at, _)| at).collect::<Vec<_>>();
        starts.push(word.len());
        if starts.len() == 2 {
            visit(word);
        }
        for pair in starts.windows(3) {
            visit(&word[pair[0]..pair[2]]);
        }
    }
}

/// Split a body at blank lines, and a longer paragraph at whitespace.
pub fn passages(body: &str) -> Vec<String> {
    static BLANK: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"\n[ \t]*\n").unwrap());
    let body = body.replace("\r\n", "\n");
    let mut out = Vec::new();
    for paragraph in BLANK.split(&body) {
        let (mut current, mut size) = (String::new(), 0);
        for mut word in paragraph.split_whitespace() {
            while let Some((end, _)) = word.char_indices().nth(PASSAGE) {
                if size > 0 {
                    out.push(std::mem::take(&mut current));
                    size = 0;
                }
                out.push(word[..end].into());
                word = &word[end..];
            }
            let length = word.chars().count();
            if size > 0 && size + 1 + length > PASSAGE {
                out.push(std::mem::take(&mut current));
                size = 0;
            }
            if size > 0 {
                current.push(' ');
                size += 1;
            }
            current.push_str(word);
            size += length;
        }
        if size > 0 {
            out.push(current);
        }
    }
    out
}

/// The start of text that fits in size bytes, without half a character.
pub fn cut(text: &str, size: usize) -> &str {
    &text[..text.floor_char_boundary(size)]
}

/// The part of text that fits in size bytes and holds the most words of the
/// question. They are in its middle, because the answer stands around them.
pub fn around(text: &str, question: &str, size: usize) -> String {
    if text.len() <= size {
        return text.into();
    }
    let mut words = HashSet::new();
    terms(question, |word| {
        words.insert(word.to_owned());
    });
    // Characters between two parts that are compared.
    const STEP: usize = 10;
    let chars = text.chars().collect::<Vec<_>>();
    let rest = |from: usize| chars[from..].iter().collect::<String>();
    // The parts from first to first+run hold the most words.
    let (mut first, mut run, mut most, mut last) = (0, 0, None, None);
    for i in 0..chars.len().div_ceil(STEP) {
        let rest = rest(i * STEP);
        if last.is_none() && rest.len() <= size {
            last = Some(i);
        }
        let mut found = HashSet::new();
        terms(cut(&rest, size), |word| {
            if let Some(word) = words.get(word) {
                found.insert(word);
            }
        });
        let found = Some(found.len());
        if found > most {
            (first, run, most) = (i, 0, found);
        } else if found == most && i == first + run + 1 {
            run += 1;
        }
    }
    let start = (first + run / 2).min(last.unwrap_or(0)) * STEP;
    let end = start + cut(&rest(start), size).chars().count();
    // The rest of a number or a word that a cut goes through would read as
    // another one. A longer run than this is neither, and dropping it could
    // leave nothing.
    const LONGEST: usize = 32;
    let (mut from, mut to) = (start, end);
    while from < end && joined(&chars, from) {
        from += 1;
    }
    while to > start && joined(&chars, to) {
        to -= 1;
    }
    let start = if from - start <= LONGEST { from } else { start };
    let end = if end - to <= LONGEST { to } else { end };
    chars[start..end.max(start)].iter().collect()
}

/// Whether a cut before the character at this place goes through a word or a
/// number.
fn joined(chars: &[char], at: usize) -> bool {
    static LETTER: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^[\p{L}\p{Nd}]$").unwrap());
    static DIGIT: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^\p{Nd}$").unwrap());
    let is = |class: &Regex, at: usize| {
        chars
            .get(at)
            .is_some_and(|c| class.is_match(c.encode_utf8(&mut [0; 4])))
    };
    let part = |at: usize| {
        is(&LETTER, at) && !is(&UNSPACED, at)
            || matches!(chars[at], '.' | ',') && at > 0 && is(&DIGIT, at - 1) && is(&DIGIT, at + 1)
    };
    at > 0 && at < chars.len() && part(at - 1) && part(at)
}
