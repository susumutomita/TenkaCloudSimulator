//! The words of a CQL type, as both the control plane and CQL read them.

/// The deepest nesting of frozen collections that the service allows.
pub const FROZEN_LEVELS: usize = 8;

/// The scalar types of the service's list of data types.
pub const SCALARS: [&str; 20] = [
    "ascii",
    "bigint",
    "blob",
    "boolean",
    "counter",
    "date",
    "decimal",
    "double",
    "float",
    "inet",
    "int",
    "smallint",
    "text",
    "time",
    "timestamp",
    "timeuuid",
    "tinyint",
    "uuid",
    "varchar",
    "varint",
];
const COLLECTIONS: [&str; 5] = ["list", "set", "map", "tuple", "frozen"];

/// Lowercase letter by letter, so a text never changes with its neighbors.
pub fn lower(text: &str) -> String {
    text.chars()
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect()
}

/// The deepest nesting of frozen keywords in a type.
pub fn frozen_depth(text: &str) -> usize {
    let text = lower(text);
    let (mut deepest, mut depth, mut word) = (0, 0, 0);
    let mut open = Vec::new();
    for (i, c) in text.char_indices() {
        match c {
            '<' => {
                let frozen = text[word..i].trim() == "frozen";
                open.push(frozen);
                if frozen {
                    depth += 1;
                    deepest = deepest.max(depth);
                }
            }
            '>' => {
                if open.pop() == Some(true) {
                    depth -= 1;
                }
            }
            ',' => {}
            _ => continue,
        }
        word = i + 1;
    }
    deepest
}

/// Whether this is a scalar type or a collection of them. A user-defined type
/// is allowed where `frozen` is set: directly inside frozen, and as the whole
/// type of a table column.
pub fn is_type(text: &str, frozen: bool) -> bool {
    let text = lower(text.trim());
    let Some((head, rest)) = text.split_once('<') else {
        return SCALARS.contains(&text.as_str()) || frozen && identifier(&text);
    };
    let head = head.trim();
    let Some(rest) = rest
        .strip_suffix('>')
        .filter(|_| COLLECTIONS.contains(&head))
    else {
        return false;
    };
    let Some(arguments) = arguments(rest) else {
        return false;
    };
    let count = match head {
        "map" => arguments.len() == 2,
        "tuple" => true,
        _ => arguments.len() == 1,
    };
    count
        && arguments
            .iter()
            .all(|argument| is_type(argument, head == "frozen"))
}

/// Cut a parameter list at its own commas. None when a bracket is open.
fn arguments(text: &str) -> Option<Vec<&str>> {
    let (mut depth, mut start) = (0_i64, 0);
    let mut out = Vec::new();
    for (i, c) in text.char_indices() {
        match c {
            '<' => depth += 1,
            '>' => depth -= 1,
            ',' if depth == 0 => {
                out.push(&text[start..i]);
                start = i + 1;
            }
            _ => {}
        }
    }
    out.push(&text[start..]);
    (depth == 0).then_some(out)
}

fn identifier(text: &str) -> bool {
    text.starts_with(|c: char| c.is_ascii_lowercase())
        && text
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
}

/// The user-defined types that a stored type names. A word is a collection
/// only where `<` follows it, so a user-defined type may be called `list`.
pub fn references(text: &str, found: &mut Vec<String>) {
    let text = lower(text);
    let ends = |c: char| matches!(c, '<' | '>' | ',') || c.is_whitespace();
    let mut rest = text.as_str();
    while let Some(start) = rest.find(|c| !ends(c)) {
        rest = &rest[start..];
        let (word, after) = rest.split_at(rest.find(ends).unwrap_or(rest.len()));
        rest = after;
        if !after.trim_start().starts_with('<')
            && !SCALARS.contains(&word)
            && !found.iter().any(|known| known == word)
        {
            found.push(word.into());
        }
    }
}
