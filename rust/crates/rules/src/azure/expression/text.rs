//! Text operations count Unicode scalar positions, but budgets count UTF-8 bytes.
use super::*;

// Go uses single-code-point casing, not contextual casing or expansions.
pub(super) fn lower(s: &str) -> String {
    s.chars()
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect()
}
pub fn upper(s: &str) -> String {
    s.chars()
        .map(|c| {
            let mut mapped = c.to_uppercase();
            let first = mapped.next().unwrap_or(c);
            if mapped.next().is_none() {
                return first;
            }
            // Greek vowels with iota subscript also have a simple titlecase form.
            match unicode_case_mapping::to_titlecase(c) {
                [first, 0, 0] => char::from_u32(first).filter(|v| *v != '\0').unwrap_or(c),
                _ => c,
            }
        })
        .collect()
}

impl Budget<'_> {
    fn search_cost(&mut self, s: &str, part: &str) -> Result<(), String> {
        self.step(1 + s.len().saturating_add(part.len()) / 64)
    }

    pub(super) fn find(&mut self, args: &[Data], last: bool) -> Result<Data, String> {
        if let Array(items) = &args[0] {
            let mut found = -1;
            for (i, item) in items.iter().enumerate() {
                if self.equal(item, &args[1])? {
                    found = i as i64;
                    if !last {
                        break;
                    }
                }
            }
            return Ok(Integer(found));
        }
        let s = args[0].text_arg()?;
        let part = args[1].text_arg()?;
        self.grow(s.len().saturating_add(part.len()))?;
        let s = lower(s);
        let part = lower(part);
        self.search_cost(&s, &part)?;
        let at = if last { s.rfind(&part) } else { s.find(&part) };
        Ok(Integer(at.map_or(-1, |i| s[..i].chars().count() as i64)))
    }

    pub(super) fn split(&mut self, args: &[Data]) -> Result<Data, String> {
        let text = args[0].text_arg()?;
        let separators = match &args[1] {
            Array(list) => list.as_slice(),
            value => core::slice::from_ref(value),
        };
        self.step(separators.len())?;
        let mut pieces = alloc::vec![text];
        for separator in separators {
            let by = separator.text_arg()?;
            if by.is_empty() {
                continue;
            }
            self.grow(text.len())?;
            let mut next = Vec::new();
            for piece in pieces {
                self.search_cost(piece, by)?;
                let mut from = 0;
                for (at, _) in piece.match_indices(by) {
                    self.step(1)?;
                    next.push(&piece[from..at]);
                    from = at + by.len();
                }
                next.push(&piece[from..]);
            }
            pieces = next;
        }
        Ok(Data::array(
            pieces.into_iter().map(|s| Text(s.into())).collect(),
        ))
    }

    pub(super) fn pad(&mut self, args: &[Data]) -> Result<Data, String> {
        let text = self.as_text(&args[0])?;
        let width = args[1].integer_arg()?;
        let pad = args.get(2).map(Data::text_arg).transpose()?.unwrap_or(" ");
        let count = width.wrapping_sub(text.chars().count() as i64);
        let limit = super::super::MAX_LENGTH;
        if pad.chars().count() != 1 || count > limit as i64 {
            return Err(format!(
                "expected one padding character and at most {limit} of them."
            ));
        }
        if count <= 0 {
            return Ok(Text(text));
        }
        self.grow(text.len().saturating_add(count as usize * pad.len()))?;
        Ok(Text((pad.repeat(count as usize) + &text).into()))
    }

    pub(super) fn texts(&mut self, name: &str, args: &[Data]) -> Result<Data, String> {
        let mut parts = Vec::with_capacity(args.len());
        for value in args {
            let text = value.text_arg()?;
            self.grow(text.len())?;
            parts.push(text);
        }
        let given = |at: usize| parts.get(at).copied().unwrap_or_default();
        let (s, part, replacement) = (given(0), given(1), given(2));
        match name {
            "tolower" => Ok(Text(lower(s).into())),
            "toupper" => Ok(Text(upper(s).into())),
            "startswith" => Ok(Boolean(lower(s).starts_with(&lower(part)))),
            "endswith" => Ok(Boolean(lower(s).ends_with(&lower(part)))),
            "like" => {
                let work = (s.len() as u64).saturating_mul(part.len() as u64) / 64;
                self.step(usize::try_from(work + 1).unwrap_or(usize::MAX))?;
                Ok(Boolean(like(&lower(s), &lower(part))))
            }
            "replace" => {
                if part.is_empty() {
                    return Err("the text to replace is empty.".into());
                }
                self.search_cost(s, part)?;
                let mut out = String::new();
                let mut from = 0;
                for (at, _) in s.match_indices(part) {
                    self.grow(replacement.len())?;
                    out.push_str(&s[from..at]);
                    out.push_str(replacement);
                    from = at + part.len();
                }
                out.push_str(&s[from..]);
                Ok(Text(out.into()))
            }
            "uricomponent" => Ok(Text(uri::component(s).into())),
            "uricomponenttostring" => decoded(s),
            "uri" => Ok(Text(uri::joined(s, part)?.into())),
            "datauritostring" => {
                let (header, data) = s
                    .split_once(',')
                    .filter(|(header, _)| header.starts_with("data:"))
                    .ok_or("the value is not a data URI.")?;
                if header.ends_with(";base64") {
                    return Ok(Text(
                        self.conversion()?.text("base64tostring", &[data])?.into(),
                    ));
                }
                decoded(data)
            }
            "base64tojson" => {
                let text = self.conversion()?.text("base64tostring", &[s])?;
                self.json(&text)
            }
            _ => Ok(Text(self.conversion()?.text(name, &parts)?.into())),
        }
    }
}

fn decoded(text: &str) -> Result<Data, String> {
    Ok(Text(
        uri::unescaped(text)
            .ok_or("the value is not a URI-encoded string.")?
            .into(),
    ))
}

fn like(s: &str, pattern: &str) -> bool {
    let text: Vec<_> = s.chars().collect();
    let pat: Vec<_> = pattern.chars().collect();
    let (mut i, mut j) = (0, 0);
    let mut star = None;
    while i < text.len() {
        match pat.get(j) {
            Some('*') => {
                j += 1;
                star = Some((i, j));
            }
            Some(&c) if c == '?' || c == text[i] => {
                i += 1;
                j += 1;
            }
            _ => {
                let Some((start, after)) = star else {
                    return false;
                };
                i = start + 1;
                j = after;
                star = Some((i, j));
            }
        }
    }
    pat[j..].iter().all(|&c| c == '*')
}

#[cfg(test)]
mod tests {
    use super::super::super::parse;
    use super::*;

    #[test]
    fn matching_and_generated_bytes() {
        let d = Dialect::Template;
        let mut check = || Ok(());
        let mut b = Budget::new(1000, 1000, &mut check);
        for (s, want) in [
            ("lastIndexOf('京aaa','AA')", Integer(2)),
            ("indexOf(createArray('a','b','a'),'a')", Integer(0)),
            ("toUpper('Straße')", Text("STRAßE".into())),
            ("toLower('İΣ')", Text("iσ".into())),
            (
                "and(startsWith('Hello','HE'),endsWith('Hello','LO'),like('a京b','A*?b'))",
                Boolean(true),
            ),
            (
                "join(split('a,b;;c',createArray(',',';')),'|')",
                Text("a|b||c".into()),
            ),
            ("padLeft(123,5,'0')", Text("00123".into())),
        ] {
            assert_eq!(b.eval(&parse(s, d).unwrap(), d), Ok(want), "{s}");
        }
        let node = parse("replace('aaaa','aa','雪')", d).unwrap();
        let mut b = Budget::new(100, 15, &mut check);
        assert_eq!(b.eval(&node, d), Ok(Text("雪雪".into())));
        let mut b = Budget::new(100, 14, &mut check);
        assert!(b.eval(&node, d).is_err() && b.spent().is_some());
    }
}
