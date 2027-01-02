//! Comments do not change what a text means. They do change where a block ends, and
//! so the line that a failure names.
use super::{
    Mark, Res,
    scanner::{Kind, Scanner},
};

/// How far Go looks for a comment.
const AHEAD: usize = 512;

#[derive(Default)]
pub(super) struct Comment {
    pub scan: Mark,
    pub token: Mark,
    pub start: Mark,
    pub end: Mark,
    pub head: Vec<u8>,
    pub line: Vec<u8>,
}

impl Scanner<'_> {
    /// A comment behind the `-` of a list belongs to what follows.
    pub(super) fn lift_line_comment(&mut self) {
        let [.., first, second] = self.tokens.as_slice() else {
            return;
        };
        if first.kind != Kind::BlockSequenceStart
            || second.kind != Kind::BlockEntry
            || self.is_break(0)
        {
            return;
        }
        let mark = self.mark;
        if let Some(comment) = self.comments.last_mut().filter(|one| !one.line.is_empty()) {
            comment.head = std::mem::take(&mut comment.line);
            if comment.start.line == mark.line - 1 {
                comment.token = mark;
            }
        }
    }

    /// Reads the comment that begins `ahead` bytes further, up to the end of its line.
    fn take_comment(&mut self, ahead: usize, start: &mut Mark, text: &mut Vec<u8>) -> Res {
        let seen = self.mark.index + ahead as isize;
        loop {
            self.need(1)?;
            if self.is_breakz(0) {
                if self.mark.index >= seen {
                    return Ok(());
                }
                self.need(2)?;
                self.skip_line();
            } else if self.mark.index >= seen {
                if text.is_empty() {
                    *start = self.mark;
                }
                self.read(text);
            } else {
                self.skip();
            }
        }
    }

    pub(super) fn line_comment(&mut self, token: Mark) -> Res {
        if self.newlines > 0 {
            return Ok(());
        }
        let (mut start, mut text) = (Mark::default(), Vec::new());
        for ahead in 0..AHEAD {
            if self.need(ahead + 1).is_err() {
                break;
            }
            if self.is_blank(ahead) {
                continue;
            }
            if self.reader.at(ahead) == b'#' {
                self.take_comment(ahead, &mut start, &mut text)?;
            }
            break;
        }
        if !text.is_empty() {
            self.comments.push(Comment {
                token,
                start,
                line: text,
                ..Comment::default()
            });
        }
        Ok(())
    }

    pub(super) fn scan_comments(&mut self, mut scan: Mark) -> Res {
        let count = self.tokens.len();
        let mut last = &self.tokens[count - 1];
        if last.kind == Kind::FlowEntry && count > 1 {
            last = &self.tokens[count - 2];
        }
        let is_value = last.kind == Kind::Value;
        let mut token = last.start;
        let mut start = Mark::default();
        let mut indent = self.indent.max(0);
        let (mut recent_empty, mut first_empty) = (false, self.newlines <= 1);
        let (mut line, mut column) = (self.mark.line, self.mark.column);
        let mut text = Vec::new();
        // A comment that begins on this line belongs to what is before it.
        let mut foot = -1;
        if scan.line > 0 {
            foot = self.mark.line - self.newlines + 1;
            if self.newlines == 0 && self.mark.column > 1 {
                foot += 1;
            }
        }
        let mut ahead = 0;
        while ahead < AHEAD {
            if self.need(ahead + 1).is_err() {
                break;
            }
            column += 1;
            if self.is_blank(ahead) {
                ahead += 1;
                continue;
            }
            let char = self.reader.at(ahead);
            let here = Mark {
                index: self.mark.index + ahead as isize,
                line,
                column,
            };
            let closes = self.flow_level > 0 && matches!(char, b']' | b'}');
            let mut ends = false;
            if closes || self.is_breakz(ahead) {
                if closes || !recent_empty {
                    let foreign = start.column - 1 < indent;
                    if closes || first_empty && (start.line == foot && !is_value || foreign) {
                        if !text.is_empty() {
                            if foreign {
                                token = start;
                            }
                            ends = true;
                        }
                    } else if !text.is_empty() && char != 0 {
                        text.push(b'\n');
                    }
                }
            } else {
                ends = !text.is_empty() && column - 1 < indent && column != start.column;
            }
            // This one ends a block. Only its place counts.
            if ends {
                text.clear();
                self.comments.push(Comment {
                    scan,
                    token,
                    start,
                    end: here,
                    ..Comment::default()
                });
                (scan, token) = (here, here);
            }
            if closes || self.is_breakz(ahead) {
                if !self.is_break(ahead) {
                    break;
                }
                (first_empty, recent_empty) = (false, true);
                column = 0;
                line += 1;
                ahead += 1;
                continue;
            }
            if char != b'#' {
                break;
            }
            if text.is_empty() {
                start = here;
            } else {
                text.push(b'\n');
            }
            recent_empty = false;
            self.take_comment(ahead, &mut Mark::default(), &mut text)?;
            // Go starts again behind the first byte after the comment.
            ahead = 1;
            column = 0;
            line = self.mark.line;
            indent = self.indent.max(0);
        }
        if !text.is_empty() {
            self.comments.push(Comment {
                scan,
                token: start,
                start,
                end: Mark {
                    index: self.mark.index + ahead as isize - 1,
                    line,
                    column,
                },
                head: text,
                ..Comment::default()
            });
        }
        Ok(())
    }
}
