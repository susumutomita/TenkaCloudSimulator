//! Keys without `?`, and the blocks that an indentation begins and ends.
use super::{DEPTH, Kind, Scanner, SimpleKey};
use crate::provision::yaml::{Mark, Res};

impl Scanner<'_> {
    /// A key has to be on one line, and its colon within 1024 characters.
    pub(super) fn is_valid(&mut self, key: usize) -> Res<bool> {
        let found = self.simple_keys[key];
        if !found.possible {
            return Ok(false);
        }
        if found.mark.line < self.mark.line || found.mark.index + 1024 < self.mark.index {
            if found.required {
                return self.fail(found.mark, "could not find expected ':'");
            }
            self.simple_keys[key].possible = false;
            return Ok(false);
        }
        Ok(true)
    }

    pub(super) fn save_simple_key(&mut self) -> Res {
        let required = self.flow_level == 0 && self.indent == self.mark.column;
        if self.simple_key_allowed {
            let key = SimpleKey {
                possible: true,
                required,
                token: self.parsed + (self.tokens.len() - self.head),
                mark: self.mark,
            };
            self.remove_simple_key()?;
            let last = self.simple_keys.len() - 1;
            self.simple_keys[last] = key;
            self.simple_keys_by_token.insert(key.token, last);
        }
        Ok(())
    }

    pub(super) fn remove_simple_key(&mut self) -> Res {
        let Some(&last) = self.simple_keys.last() else {
            return Ok(());
        };
        if last.possible {
            if last.required {
                return self.fail(last.mark, "could not find expected ':'");
            }
            if let Some(last) = self.simple_keys.last_mut() {
                last.possible = false;
            }
            self.simple_keys_by_token.remove(&last.token);
        }
        Ok(())
    }

    pub(super) fn roll(
        &mut self,
        column: isize,
        token: Option<usize>,
        kind: Kind,
        mark: Mark,
    ) -> Res {
        if self.flow_level == 0 && self.indent < column {
            self.indents.push(self.indent);
            self.indent = column;
            if self.indents.len() > DEPTH {
                let key = self.simple_keys.last().copied().unwrap_or_default();
                return self.fail(key.mark, format!("exceeded max depth of {DEPTH}"));
            }
            let at = token.and_then(|token| token.checked_sub(self.parsed));
            self.insert(at, kind, mark, mark);
        }
        Ok(())
    }

    /// Ends each block that is indented further than `column`.
    pub(super) fn unroll(&mut self, column: isize, scan: Mark) {
        if self.flow_level > 0 {
            return;
        }
        let mut block = scan;
        block.index -= 1;
        while self.indent > column {
            // The end of a block stands before the comments that follow it.
            let mut stop = block.index;
            for comment in self.comments.iter().rev() {
                if comment.end.index < stop {
                    break;
                }
                if comment.start.column == self.indent + 1 {
                    block = comment.start;
                }
                stop = comment.scan.index;
            }
            self.insert(None, Kind::BlockEnd, block, block);
            self.indent = self.indents.pop().unwrap_or(-1);
        }
    }

    pub(super) fn skip_to_token(&mut self) -> Res {
        let scan = self.mark;
        loop {
            self.need(1)?;
            if self.mark.column == 0 && self.reader.is_marked() {
                self.skip();
            }
            self.need(1)?;
            // A tab is no indentation.
            while self.reader.at(0) == b' '
                || (self.flow_level > 0 || !self.simple_key_allowed) && self.reader.at(0) == b'\t'
            {
                self.skip();
                self.need(1)?;
            }
            self.lift_line_comment();
            if self.reader.at(0) == b'#' {
                self.scan_comments(scan)?;
            }
            if !self.is_break(0) {
                return Ok(());
            }
            self.need(2)?;
            self.skip_line();
            if self.flow_level == 0 {
                self.simple_key_allowed = true;
            }
        }
    }
}
