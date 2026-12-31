//! Anchored SimpleDB Select subset. Parsed names and values are data,
//! never SQL fragments. Syntax errors precede sort and limit validation.
use super::{INVALID, Result, domain_name, valid_text};
use alloc::string::String;
const BAD: &str = "InvalidQueryExpression";

#[derive(Debug)]
pub struct Plan {
    pub domain: String,
    pub attr: String,
    pub name_op: &'static str,
    pub value: String,
    pub names_only: bool,
    pub desc: bool,
    pub limit: usize,
}

struct Parser<'a>(&'a str);
impl<'a> Parser<'a> {
    fn space(&mut self) -> bool {
        let old = self.0.len();
        self.0 = self.0.trim_start_matches([' ', '\t', '\n', '\r', '\x0c']);
        self.0.len() != old
    }
    fn take(&mut self, prefix: &str) -> bool {
        if let Some(rest) = self.0.strip_prefix(prefix) {
            self.0 = rest;
            true
        } else {
            false
        }
    }
    fn keyword(&mut self, word: &str) -> bool {
        let mut chars = self.0.chars();
        for expected in word.chars() {
            let Some(c) = chars.next() else {
                return false;
            };
            if !(c.eq_ignore_ascii_case(&expected) || c == 'ſ' && expected == 's') {
                return false;
            }
        }
        self.0 = chars.as_str();
        true
    }
    fn quoted(&mut self, quote: char) -> Result<String> {
        let mut chars = self.0.chars();
        if chars.next() != Some(quote) {
            return Err(BAD);
        }
        let mut out = String::new();
        while let Some(c) = chars.next() {
            if c == quote {
                if !chars.as_str().starts_with(quote) {
                    self.0 = chars.as_str();
                    return Ok(out);
                }
                chars.next();
            }
            out.push(c);
        }
        Err(BAD)
    }
    fn ident(&mut self, reserved: bool) -> Result<String> {
        if self.0.starts_with('`') {
            let n = self.quoted('`')?;
            return (!n.is_empty() && (!reserved || valid_text(&n, false)))
                .then_some(n)
                .ok_or(BAD);
        }
        let n = self
            .0
            .bytes()
            .take_while(|b| b.is_ascii_alphanumeric() || b"_$".contains(b))
            .count();
        if n == 0 || self.0.as_bytes()[0].is_ascii_digit() {
            return Err(BAD);
        }
        let (name, rest) = self.0.split_at(n);
        self.0 = rest;
        if reserved
            && (!valid_text(name, false)
                || matches!(
                    name.to_ascii_lowercase().as_str(),
                    "or" | "and"
                        | "not"
                        | "from"
                        | "where"
                        | "select"
                        | "like"
                        | "null"
                        | "is"
                        | "order"
                        | "by"
                        | "asc"
                        | "desc"
                        | "in"
                        | "between"
                        | "intersection"
                        | "limit"
                        | "every"
                ))
        {
            return Err(BAD);
        }
        Ok(name.into())
    }
    fn digits(&mut self) -> Result<&'a str> {
        let n = self.0.bytes().take_while(u8::is_ascii_digit).count();
        if n == 0 {
            return Err(BAD);
        }
        let (digits, tail) = self.0.split_at(n);
        self.0 = tail;
        Ok(digits)
    }
}

pub fn parse_select(expr: &str) -> Result<Plan> {
    if expr.len() > 8192 {
        return Err(BAD);
    }
    let mut p = Parser(expr);
    p.space();
    if !p.keyword("select") || !p.space() {
        return Err(BAD);
    }
    let names_only = !p.take("*");
    if (names_only && !p.keyword("itemname()")) || !p.space() || !p.keyword("from") || !p.space() {
        return Err(BAD);
    }
    let domain = p.ident(true)?;
    if !domain_name(&domain) {
        return Err(BAD);
    }
    let mut plan = Plan {
        domain,
        names_only,
        attr: String::new(),
        name_op: "",
        value: String::new(),
        desc: false,
        limit: 100,
    };
    let mut gap = p.space();
    if gap && p.keyword("where") {
        if !p.space() {
            return Err(BAD);
        }
        let by_name = p.keyword("itemname()");
        if !by_name {
            plan.attr = p.ident(true)?;
        }
        p.space();
        let op = ["<=", ">=", "=", "<", ">"]
            .into_iter()
            .find(|op| p.take(op))
            .ok_or(BAD)?;
        if by_name {
            plan.name_op = op;
        } else if op != "=" {
            return Err(BAD);
        }
        p.space();
        let quote =
            p.0.chars()
                .next()
                .filter(|c| matches!(c, '\'' | '"'))
                .ok_or(BAD)?;
        plan.value = p.quoted(quote)?;
        if !valid_text(&plan.value, true) {
            return Err(BAD);
        }
        gap = p.space();
    }
    let mut bad_sort = false;
    if gap && p.keyword("order") {
        if !p.space() || !p.keyword("by") || !p.space() {
            return Err(BAD);
        }
        let by_name = p.keyword("itemname()");
        if !by_name {
            p.ident(false)?;
        }
        bad_sort = !by_name || plan.name_op.is_empty();
        gap = p.space();
        if gap {
            plan.desc = p.keyword("desc");
            if plan.desc || p.keyword("asc") {
                gap = p.space();
            }
        }
    }
    let mut number = None;
    if gap && p.keyword("limit") {
        if !p.space() {
            return Err(BAD);
        }
        number = Some(p.digits()?);
        p.space();
    }
    if !p.0.is_empty() {
        return Err(BAD);
    }
    if bad_sort {
        return Err("InvalidSortExpression");
    }
    if let Some(digits) = number {
        plan.limit = digits
            .parse()
            .ok()
            .filter(|v| (1..=2500).contains(v))
            .ok_or(INVALID)?;
    }
    Ok(plan)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn grammar_and_validation_order() {
        let p =
            parse_select("SeLect itemName() from `a-b` WHERE `a``b`='foo''bar' LIMIT 009").unwrap();
        assert!(p.names_only);
        assert_eq!(
            (p.attr.as_str(), p.value.as_str(), p.limit),
            ("a`b", "foo'bar", 9)
        );
        for (q, code) in [
            ("select * from where", BAD),
            ("select * from foo where x > 'a'", BAD),
            ("select * from foo where itemName()='x'limit 1", BAD),
            (
                "select * from foo order by x limit 0",
                "InvalidSortExpression",
            ),
            ("select * from foo order by x limit bad", BAD),
            ("select * from foo limit 2501", INVALID),
        ] {
            assert_eq!(parse_select(q).unwrap_err(), code);
        }
    }
}
