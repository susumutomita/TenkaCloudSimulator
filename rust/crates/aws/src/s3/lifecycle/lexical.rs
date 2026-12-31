//! Adapt Go's encoding/xml token stream to the tree parser. Lifecycle
//! configuration only uses element local names. Preserve qualified start/end
//! pairs, text and attribute values so malformed XML still fails validation.

fn space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\n' | '\r')
}

// Like encoding/xml, consume the directive as an opaque token. Neither
// internal declarations nor external resources enter the entity resolver.
fn directive(mut tail: &str) -> Option<&str> {
    let mut depth = 0usize;
    while let Some(i) = tail.find(['<', '>', '\'', '"']) {
        let token = &tail[i..];
        tail = &token[1..];
        match token.as_bytes()[0] {
            b'<' if tail.starts_with("!--") => tail = tail[3..].split_once("-->")?.1,
            b'<' => depth += 1,
            b'>' if depth == 0 => return Some(tail),
            b'>' => depth -= 1,
            quote => tail = tail.split_once(char::from(quote))?.1,
        }
    }
    None
}

fn start<'a>(out: &mut String, tag: &'a str) -> Option<&'a str> {
    let end = tag.find(|c| space(c) || matches!(c, '/' | '>'))?;
    let (name, mut tail) = tag.split_at(end);
    if name.is_empty() {
        return None;
    }
    out.push('<');
    out.push_str(name);
    if let Some((prefix, _)) = name.split_once(':').filter(|(prefix, _)| *prefix != "xml") {
        out.push_str(" xmlns:");
        out.push_str(prefix);
        out.push_str("='urn:local'");
    }
    loop {
        let next = tail.trim_start_matches(space);
        if let Some(rem) = next.strip_prefix("/>") {
            out.push_str("/>");
            return Some(rem);
        }
        if let Some(rem) = next.strip_prefix('>') {
            out.push('>');
            return Some(rem);
        }
        if !tail.starts_with(space) {
            return None;
        }
        let (name, value) = next.split_once('=')?;
        let key = name.trim_end_matches(space);
        if key.is_empty() || key.contains(space) || key.matches(':').count() > 1 {
            return None;
        }
        let value = value.trim_start_matches(space);
        let quote = value.chars().next().filter(|c| matches!(c, '\'' | '"'))?;
        let end = value[1..].find(quote)? + 2;
        // The decoder ignores attributes, including namespace declarations
        // and duplicates. Keep their quoted values for entity checks.
        out.push(' ');
        out.push_str(&key.replace(':', "."));
        out.push('_');
        out.push_str(&tail.len().to_string());
        out.push('=');
        out.push_str(&value[..end]);
        tail = &value[end..];
    }
}

pub(super) fn wrap(mut input: &str) -> Option<String> {
    let mut out = String::from("<input>");
    while let Some((text, rest)) = input.split_once('<') {
        out.push_str(text);
        if let Some((prefix, end)) = [("!--", "-->"), ("![CDATA[", "]]>"), ("?", "?>"), ("/", ">")]
            .into_iter()
            .find(|(prefix, _)| rest.starts_with(prefix))
        {
            let (chunk, tail) = rest[prefix.len()..].split_once(end)?;
            out.push('<');
            out.push_str(prefix);
            out.push_str(chunk);
            out.push_str(end);
            input = tail;
        } else if let Some(rest) = rest.strip_prefix('!') {
            if rest.starts_with(['-', '[', '>']) {
                return None;
            }
            input = directive(rest)?;
            // A trailing directive must fail the same check as a comment.
            out.push_str("<!---->");
        } else {
            input = start(&mut out, rest)?;
        }
    }
    out.push_str(input);
    out.push_str("</input>");
    Some(out)
}
