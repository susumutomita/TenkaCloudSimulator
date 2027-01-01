//! The template Word_Count, as its published source describes it:
//! <https://github.com/GoogleCloudPlatform/DataflowTemplates/blob/main/v1/src/main/java/com/google/cloud/teleport/templates/WordCount.java>
use alloc::{collections::BTreeMap, format, string::String, vec, vec::Vec};

pub const MAX_OUTPUT: usize = 1 << 20;
const SHARD_BYTES: usize = 16 << 10;

/// The endings that TextIO takes for a compressed file.
const COMPRESSED: [&str; 10] = [
    ".gz",
    ".bz2",
    ".zip",
    ".zst",
    ".zstd",
    ".lzo_deflate",
    ".lzo",
    ".deflate",
    ".zlib",
    ".snappy",
];

pub fn compressed(name: &str) -> bool {
    let name = name.to_lowercase();
    COMPRESSED.iter().any(|ending| name.ends_with(ending))
}

/// An object, or a pattern of objects, in a bucket.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Location<'a> {
    pub bucket: &'a str,
    pub object: &'a str,
}

impl<'a> Location<'a> {
    /// Reads gs://BUCKET/OBJECT. The object may be missing.
    pub fn read(text: &'a str) -> Option<Self> {
        let path = text.strip_prefix("gs://")?;
        let (bucket, object) = path.split_once('/').unwrap_or((path, ""));
        let edge = |b: Option<&u8>| b.is_some_and(|b| matches!(b, b'a'..=b'z' | b'0'..=b'9'));
        let inside = |b: u8| matches!(b, b'a'..=b'z' | b'0'..=b'9' | b'.' | b'_' | b'-');
        ((3..=222).contains(&bucket.len())
            && edge(bucket.as_bytes().first())
            && edge(bucket.as_bytes().last())
            && bucket.bytes().all(inside)
            && !object.contains(['\0', '\r', '\n']))
        .then_some(Self { bucket, object })
    }
}

/// The name that TextIO gives to a file of its output.
pub fn shard_name(prefix: &str, index: usize, count: usize) -> String {
    format!("{prefix}-{index:05}-of-{count:05}")
}

/// A character of a set, once or any number of times.
#[derive(Debug)]
struct Step {
    set: Vec<(char, char)>,
    not: bool,
    many: bool,
}

/// Which names an input takes. The wildcards *, **, ? and [...] mean what
/// Apache Beam reads in them: it makes a regular expression of the pattern.
#[derive(Debug)]
pub struct Pattern {
    /// The text with which every match begins.
    pub first: String,
    /// None for the one name that is first.
    steps: Option<Vec<Step>>,
}

impl Pattern {
    /// None when the pattern has no meaning, as with a bracket left open.
    pub fn read(object: &str) -> Option<Self> {
        let Some(at) = object.find(['*', '?', '[']) else {
            return Some(Self {
                first: object.into(),
                steps: None,
            });
        };
        Some(Self {
            first: object[..at].into(),
            steps: Some(steps(&expression(object))?),
        })
    }

    /// A pattern of wildcards matches no name that ends with a slash.
    pub fn matches(&self, name: &str) -> bool {
        let Some(steps) = &self.steps else {
            return name == self.first;
        };
        // The steps that may take the next character, in ascending order. The
        // step after the last one means that the name ends here.
        fn open(steps: &[Step], from: usize, next: &mut Vec<usize>) {
            for at in from..=steps.len() {
                if next.last().is_none_or(|last| *last < at) {
                    next.push(at);
                }
                if !steps.get(at).is_some_and(|step| step.many) {
                    break;
                }
            }
        }
        let mut now = Vec::new();
        open(steps, 0, &mut now);
        for c in name.chars() {
            let mut next = Vec::new();
            for at in now {
                let Some(step) = steps.get(at) else { continue };
                if step
                    .set
                    .iter()
                    .any(|(low, high)| (*low..=*high).contains(&c))
                    != step.not
                {
                    open(steps, if step.many { at } else { at + 1 }, &mut next);
                }
            }
            now = next;
        }
        !name.ends_with('/') && now.last() == Some(&steps.len())
    }
}

/// The regular expression that Beam makes of a pattern.
fn expression(object: &str) -> String {
    const WILDCARDS: [(&str, &str); 4] =
        [("**/*", ".*"), ("**", ".*"), ("*", "[^/]*"), ("?", "[^/]")];
    let (mut out, mut rest) = (String::new(), object);
    while let Some(c) = rest.chars().next() {
        let found = WILDCARDS
            .iter()
            .find_map(|(from, to)| Some((rest.strip_prefix(from)?, to)));
        if let Some((tail, to)) = found {
            out.push_str(to);
            rest = tail;
            continue;
        }
        if ".+{}()|^$".contains(c) {
            out.push('\\');
        }
        out.push(c);
        rest = &rest[c.len_utf8()..];
    }
    out
}

/// Reads the next character.
fn take(rest: &mut &str) -> Option<char> {
    let c = rest.chars().next()?;
    *rest = &rest[c.len_utf8()..];
    Some(c)
}

fn skip(rest: &mut &str, wanted: char) -> bool {
    let tail = rest.strip_prefix(wanted);
    *rest = tail.unwrap_or(rest);
    tail.is_some()
}

/// Reads what expression can write: no groups, and a star only after a dot or
/// a set.
fn steps(expression: &str) -> Option<Vec<Step>> {
    let (mut steps, mut rest) = (Vec::new(), expression);
    while let Some(c) = take(&mut rest) {
        let (set, not) = match c {
            '.' => (vec![], true),
            '[' => set(&mut rest)?,
            '\\' => {
                let c = take(&mut rest)?;
                (vec![(c, c)], false)
            }
            c => (vec![(c, c)], false),
        };
        let many = skip(&mut rest, '*');
        steps.push(Step { set, not, many });
    }
    Some(steps)
}

/// Reads a set behind its opening bracket.
fn set(rest: &mut &str) -> Option<(Vec<(char, char)>, bool)> {
    let member = |rest: &mut &str| {
        skip(rest, '\\');
        take(rest)
    };
    let not = skip(rest, '^');
    let mut ranges = Vec::new();
    loop {
        let named = rest.strip_prefix("[:").and_then(|t| t.split_once(":]"));
        if let Some((name, tail)) = named {
            ranges.extend_from_slice(class(name)?);
            *rest = tail;
        } else {
            let low = member(rest)?;
            // A dash at the end stands for itself.
            let range = rest.len() > 1 && !rest.starts_with("-]") && skip(rest, '-');
            let high = if range { member(rest)? } else { low };
            if high < low {
                return None;
            }
            ranges.push((low, high));
        }
        if skip(rest, ']') {
            return Some((ranges, not));
        }
    }
}

/// The characters of a class such as [:alpha:].
fn class(name: &str) -> Option<&'static [(char, char)]> {
    Some(match name {
        "alnum" => &[('0', '9'), ('A', 'Z'), ('a', 'z')],
        "alpha" => &[('A', 'Z'), ('a', 'z')],
        "ascii" => &[('\0', '\x7f')],
        "blank" => &[('\t', '\t'), (' ', ' ')],
        "cntrl" => &[('\0', '\x1f'), ('\x7f', '\x7f')],
        "digit" => &[('0', '9')],
        "graph" => &[('!', '~')],
        "lower" => &[('a', 'z')],
        "print" => &[(' ', '~')],
        "punct" => &[('!', '/'), (':', '@'), ('[', '`'), ('{', '~')],
        "space" => &[('\t', '\r'), (' ', ' ')],
        "upper" => &[('A', 'Z')],
        "word" => &[('0', '9'), ('A', 'Z'), ('_', '_'), ('a', 'z')],
        "xdigit" => &[('0', '9'), ('A', 'F'), ('a', 'f')],
        _ => return None,
    })
}

/// The output of a run has more bytes than its limit.
#[derive(Debug, PartialEq, Eq)]
pub struct TooLong;

/// The counts of one run.
#[derive(Debug, Default)]
pub struct WordCount {
    pub words: BTreeMap<String, i64>,
    /// The bytes of the output if every count had one digit.
    least: usize,
    pub objects: i64,
    pub bytes: i64,
    pub lines: i64,
    pub empty: i64,
    pub tokens: i64,
}

impl WordCount {
    /// Counts the words of one object. It ends as soon as the output must be
    /// larger than its limit, which also bounds the words in memory. A line
    /// ends with \n, \r or \r\n. A word is a run of ASCII letters and
    /// apostrophes, and its letter case counts.
    pub fn add(&mut self, data: &[u8]) -> Result<(), TooLong> {
        self.objects += 1;
        self.bytes += data.len() as i64;
        // TextIO drops the byte order mark at the start of an object.
        let mut data = data.strip_prefix("\u{feff}".as_bytes()).unwrap_or(data);
        while !data.is_empty() {
            let end = data.iter().position(|b| matches!(b, b'\r' | b'\n'));
            let (line, rest) = data.split_at(end.unwrap_or(data.len()));
            data = rest
                .strip_prefix(b"\r\n")
                .unwrap_or(rest.get(1..).unwrap_or_default());
            self.lines += 1;
            if line.iter().all(|b| *b <= b' ') {
                self.empty += 1;
                continue;
            }
            for word in line.split(|b| !b.is_ascii_alphabetic() && *b != b'\'') {
                let word = core::str::from_utf8(word).unwrap_or_default();
                if word.is_empty() {
                    continue;
                }
                self.tokens += 1;
                if let Some(n) = self.words.get_mut(word) {
                    *n += 1;
                    continue;
                }
                self.words.insert(word.into(), 1);
                self.least += word.len() + ": 1\n".len();
                if self.least > MAX_OUTPUT {
                    return Err(TooLong);
                }
            }
        }
        Ok(())
    }

    /// The counts in the order of the words. Beam promises no order and leaves
    /// the number of files to the runner; it writes at least one.
    pub fn shards(&self) -> Result<Vec<String>, TooLong> {
        let (mut all, mut last, mut written) = (Vec::new(), String::new(), 0);
        for (word, n) in &self.words {
            if last.len() >= SHARD_BYTES {
                all.push(core::mem::take(&mut last));
            }
            let line = format!("{word}: {n}\n");
            written += line.len();
            if written > MAX_OUTPUT {
                return Err(TooLong);
            }
            last.push_str(&line);
        }
        all.push(last);
        Ok(all)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn counts_the_words_of_lines_within_the_limit_of_the_output() {
        let mut count = WordCount::default();
        count
            .add("\u{feff}Don't stop, stop\r\n \t\nStop 2x".as_bytes())
            .unwrap();
        count.add("caf\u{e9} stop\r".as_bytes()).unwrap();
        assert_eq!(
            count.shards().unwrap(),
            ["Don't: 1\nStop: 1\ncaf: 1\nstop: 3\nx: 1\n"]
        );
        assert_eq!((count.lines, count.empty, count.tokens), (4, 1, 7));
        // Nine of a word fill the limit. The tenth takes one byte more.
        let long = "a".repeat(MAX_OUTPUT - ": 9\n".len());
        let mut full = WordCount::default();
        for _ in 0..9 {
            full.add(long.as_bytes()).unwrap();
        }
        assert_eq!(full.shards().unwrap()[0].len(), MAX_OUTPUT);
        full.add(long.as_bytes()).unwrap();
        assert_eq!(full.shards(), Err(TooLong));
        assert_eq!(full.add(b"b"), Err(TooLong));
        assert_eq!(WordCount::default().shards().unwrap(), [""]);
    }

    #[test]
    fn patterns_mean_what_beam_reads_in_them() {
        for (pattern, yes, no) in [
            ("in/a", "in/a", "in/ab"),
            ("in/", "in/", "in/a"),
            ("in/*", "in/a.txt", "in/deep/c.txt"),
            ("in/*", "in/é", "in/"),
            ("in/**", "in/deep/c.txt", "in/deep/"),
            ("**/*.txt", "a/b/c.txt", "a/b/c.txtx"),
            ("a?c*d", "abcxdd", "a/cd"),
            ("a.b*", "a.b", "axb"),
            ("[a-c]x", "bx", "dx"),
            ("[]a]x", "]x", "bx"),
            // The circumflex loses its meaning, and a star in a set is a set.
            ("[^a]", "^", "b"),
            ("[*]", "^/[]", "*"),
            ("[[:digit:]-]", "-", "a"),
            ("x[a-]", "x-", "xb"),
        ] {
            let read = Pattern::read(pattern).unwrap();
            assert!(read.matches(yes), "{pattern} {yes}");
            assert!(!read.matches(no), "{pattern} {no}");
            assert!(yes.starts_with(&read.first));
        }
        for pattern in ["[", "a[b", "[]", "[b-a]", "[[:none:]]", "[a-*]"] {
            assert!(Pattern::read(pattern).is_none(), "{pattern}");
        }
        assert!(compressed("a.GZ") && !compressed("gz"));
        let read = Location::read;
        assert_eq!(
            read("gs://b-1/a/b").map(|l| (l.bucket, l.object)),
            Some(("b-1", "a/b"))
        );
        assert!(
            read("gs://b-1").is_some() && read("gs://B-1").is_none() && read("b-1/a").is_none()
        );
    }
}
