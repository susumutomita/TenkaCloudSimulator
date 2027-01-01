//! The locations of artifacts and the names of images that an operator maps.

/// A location of artifacts. One asterisk stays in a directory and two cross
/// directories.
pub struct Location(Vec<Part>);

enum Part {
    Byte(u8),
    /// `*`: any bytes of one name.
    Name,
    /// `**`: any bytes.
    Any,
    /// `**/`: any directories, or none.
    Directories,
}

impl Location {
    pub fn new(pattern: &str) -> Self {
        let mut rest = pattern.strip_prefix("./").unwrap_or(pattern).as_bytes();
        let mut parts = Vec::new();
        while let Some((&byte, tail)) = rest.split_first() {
            let (part, length) = match byte {
                b'*' if rest.starts_with(b"**/") => (Part::Directories, 3),
                b'*' if tail.first() == Some(&b'*') => (Part::Any, 2),
                b'*' => (Part::Name, 1),
                _ => (Part::Byte(byte), 1),
            };
            parts.push(part);
            rest = &rest[length..];
        }
        Self(parts)
    }

    /// Follow all ways at once, so that no pattern takes exponential time.
    pub fn matches(&self, name: &str) -> bool {
        let parts = &self.0;
        let mut at = vec![false; parts.len() + 1];
        at[0] = true;
        // A part that can be empty also lets the next one begin here.
        let skip = |at: &mut [bool]| {
            for (i, part) in parts.iter().enumerate() {
                at[i + 1] |= at[i] && !matches!(part, Part::Byte(_));
            }
        };
        skip(&mut at);
        // `**/` ends after a slash, and only the start of a name has none.
        let mut inside = vec![false; parts.len()];
        for byte in name.bytes() {
            let mut next = vec![false; parts.len() + 1];
            for (i, part) in parts.iter().enumerate() {
                match part {
                    Part::Byte(b) => next[i + 1] |= at[i] && *b == byte,
                    Part::Name => next[i] |= at[i] && byte != b'/',
                    Part::Any => next[i] |= at[i],
                    Part::Directories => {
                        inside[i] |= at[i];
                        next[i + 1] |= inside[i] && byte == b'/';
                    }
                }
            }
            skip(&mut next);
            at = next;
        }
        at[parts.len()]
    }
}

/// The name in `options` that covers a CodeBuild image. A name with an asterisk
/// at its end covers every image with that beginning. The exact name wins, and
/// then the longest.
pub fn image_option<'a>(
    options: impl IntoIterator<Item = &'a str>,
    image: &str,
) -> Option<&'a str> {
    let mut best: Option<&str> = None;
    for option in options {
        if option == image {
            return Some(option);
        }
        if option
            .strip_suffix('*')
            .is_some_and(|beginning| image.starts_with(beginning))
            && best.is_none_or(|known| option.len() > known.len())
        {
            best = Some(option);
        }
    }
    best
}
