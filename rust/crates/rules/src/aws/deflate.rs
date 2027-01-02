//! Raw RFC 1951 stream, equal to the one of Go 1.26. Lambda exposes the
//! SHA-256 of an archive, and an update of a stack compares what a template
//! holds, so even equivalent compression with different block boundaries or
//! tie breaking changes a result.
use alloc::{vec, vec::Vec};

/// How far the search for a match goes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Level {
    /// Level 5, which archive/zip uses.
    Archive,
    /// Level 6, the default of compress/gzip.
    Default,
}

const LENGTHS: [usize; 29] = [
    3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 15, 17, 19, 23, 27, 31, 35, 43, 51, 59, 67, 83, 99, 115, 131,
    163, 195, 227, 258,
];
const DISTANCES: [usize; 30] = [
    1, 2, 3, 4, 5, 7, 9, 13, 17, 25, 33, 49, 65, 97, 129, 193, 257, 385, 513, 769, 1025, 1537,
    2049, 3073, 4097, 6145, 8193, 12289, 16385, 24577,
];
const ORDER: [usize; 19] = [
    16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15,
];

#[derive(Default)]
struct Bits {
    bytes: Vec<u8>,
    pending: usize,
    n: usize,
}
impl Bits {
    fn add(&mut self, v: usize, width: usize) {
        self.pending |= v << self.n;
        self.n += width;
        while self.n >= 8 {
            self.bytes.push(self.pending as u8);
            self.n -= 8;
            self.pending >>= 8;
        }
    }
    fn stored(&mut self, data: &[u8], last: bool) {
        self.add(usize::from(last), 3);
        self.add(0, (8 - self.n) % 8);
        let n = data.len() as u16;
        self.bytes.extend(n.to_le_bytes());
        self.bytes.extend((!n).to_le_bytes());
        self.bytes.extend(data);
    }
}

// Length-limited Huffman coding by package-merge. At equal weights select
// packages before leaves, then assign shorter codes to higher symbol IDs.
fn lengths(freq: &[usize], limit: usize) -> Vec<usize> {
    let mut sorted: Vec<_> = freq
        .iter()
        .copied()
        .enumerate()
        .filter_map(|(i, f)| (f != 0).then_some((f, i)))
        .collect();
    sorted.sort_unstable();
    let n = sorted.len();
    let mut result = vec![0; freq.len()];
    if n <= 2 {
        for (_, i) in sorted {
            result[i] = 1;
        }
        return result;
    }
    let leaves: Vec<_> = sorted.iter().map(|&(f, _)| f).collect();
    let mut weights = leaves.clone();
    let mut steps = Vec::new();
    for _ in 1..limit.min(n - 1) {
        let mut pairs = weights
            .as_chunks::<2>()
            .0
            .iter()
            .map(|p| p[0] + p[1])
            .peekable();
        let mut merged = Vec::with_capacity(2 * n);
        let mut prefix = vec![0usize];
        let mut i = 0;
        while i < n || pairs.peek().is_some() {
            if pairs.peek().is_some_and(|&p| i == n || p <= leaves[i]) {
                merged.push(pairs.next().unwrap());
            } else {
                merged.push(leaves[i]);
                i += 1;
            }
            prefix.push(i);
        }
        steps.push(prefix);
        weights = merged;
    }
    let mut need = 2 * n - 2;
    let mut depths = vec![0; n];
    for prefix in steps.iter().rev() {
        let count = prefix[need];
        for d in &mut depths[..count] {
            *d += 1;
        }
        need = 2 * (need - count);
    }
    for d in &mut depths[..need] {
        *d += 1;
    }
    for ((_, i), d) in sorted.into_iter().zip(depths) {
        result[i] = d;
    }
    result
}

struct Code {
    width: Vec<usize>,
    bits: Vec<usize>,
}
impl Code {
    fn new(width: Vec<usize>) -> Self {
        let mut next = [0usize; 16];
        for &n in &width {
            if n != 0 {
                next[n] += 1;
            }
        }
        let mut code = 0;
        for count in &mut next {
            let total = *count;
            *count = code;
            code = (code + total) * 2;
        }
        let bits = width
            .iter()
            .map(|&n| {
                if n == 0 {
                    return 0;
                }
                let value = next[n];
                next[n] += 1;
                value.reverse_bits() >> (usize::BITS as usize - n)
            })
            .collect();
        Self { width, bits }
    }
    fn cost(&self, freq: &[usize]) -> usize {
        self.width.iter().zip(freq).map(|(w, n)| w * n).sum()
    }
    fn write(&self, b: &mut Bits, i: usize) {
        b.add(self.bits[i], self.width[i]);
    }
}

struct Header {
    runs: Vec<(usize, usize, usize)>,
    alphabet: Code,
    count: usize,
}
impl Header {
    fn new(lit: &Code, dist: &Code) -> Self {
        let widths = [lit.width.as_slice(), dist.width.as_slice()].concat();
        let mut runs = Vec::new();
        for same in widths.chunk_by(|a, b| a == b) {
            let mut n = same.len();
            let width = same[0];
            if width != 0 {
                runs.push((width, 0, 0));
                n -= 1;
                while n >= 3 {
                    let used = n.min(6);
                    runs.push((16, used - 3, 2));
                    n -= used;
                }
            } else {
                while n >= 11 {
                    let used = n.min(138);
                    runs.push((18, used - 11, 7));
                    n -= used;
                }
                if n >= 3 {
                    runs.push((17, n - 3, 3));
                    n = 0;
                }
            }
            runs.extend(core::iter::repeat_n((width, 0, 0), n));
        }
        let mut freq = [0; 19];
        for &(symbol, _, _) in &runs {
            freq[symbol] += 1;
        }
        let alphabet = Code::new(lengths(&freq, 7));
        let count = (ORDER.iter().rposition(|&i| freq[i] != 0).unwrap() + 1).max(4);
        Self {
            runs,
            alphabet,
            count,
        }
    }
    fn cost(&self) -> usize {
        17 + 3 * self.count
            + self
                .runs
                .iter()
                .map(|&(s, _, n)| self.alphabet.width[s] + n)
                .sum::<usize>()
    }
    fn write(&self, b: &mut Bits, lit: usize, dist: usize) {
        b.add(4, 3);
        b.add(lit - 257, 5);
        b.add(dist - 1, 5);
        b.add(self.count - 4, 4);
        for &s in &ORDER[..self.count] {
            b.add(self.alphabet.width[s], 3);
        }
        for &(s, v, n) in &self.runs {
            self.alphabet.write(b, s);
            b.add(v, n);
        }
    }
}

#[derive(Default)]
struct Block {
    literals: Vec<usize>,
    distances: Vec<usize>,
    tokens: Vec<(usize, usize, usize, usize)>,
    extra: usize,
}
impl Block {
    fn new() -> Self {
        Self {
            literals: vec![0; 286],
            distances: vec![0; 30],
            ..Self::default()
        }
    }
    fn literal(&mut self, v: usize) {
        self.literals[v] += 1;
        self.tokens.push((v, 0, 0, 0));
    }
    fn matched(&mut self, n: usize, offset: usize) {
        let l = LENGTHS.partition_point(|&v| v <= n) - 1;
        let d = DISTANCES.partition_point(|&v| v <= offset) - 1;
        self.tokens
            .push((257 + l, n - LENGTHS[l], d, offset - DISTANCES[d]));
        self.literals[257 + l] += 1;
        self.distances[d] += 1;
        self.extra += length_bits(l) + distance_bits(d);
    }
    // `data` is None when the window no longer holds the start of the block.
    fn flush(mut self, b: &mut Bits, data: Option<&[u8]>) {
        self.literal(256);
        while self.literals.last() == Some(&0) {
            self.literals.pop();
        }
        while self.distances.last() == Some(&0) {
            self.distances.pop();
        }
        if self.distances.is_empty() {
            self.distances.push(1);
        }
        let mut widths = vec![8; 288];
        widths[144..256].fill(9);
        widths[256..280].fill(7);
        let fixed = (Code::new(widths), Code::new(vec![5; 32]));
        let dynamic = (
            Code::new(lengths(&self.literals, 15)),
            Code::new(lengths(&self.distances, 15)),
        );
        let header = Header::new(&dynamic.0, &dynamic.1);
        let cost =
            |(a, d): &(Code, Code)| a.cost(&self.literals) + d.cost(&self.distances) + self.extra;
        let fixed_size = 3 + cost(&fixed);
        let dynamic_size = header.cost() + cost(&dynamic);
        if let Some(data) = data
            && data.len() <= 65535
            && (data.len() + 5) * 8 < fixed_size.min(dynamic_size)
        {
            b.stored(data, false);
            return;
        }
        let (lit, dist) = if dynamic_size < fixed_size {
            header.write(b, self.literals.len(), self.distances.len());
            dynamic
        } else {
            b.add(2, 3);
            fixed
        };
        for (s, x, d, y) in self.tokens {
            lit.write(b, s);
            if s > 256 {
                b.add(x, length_bits(s - 257));
                dist.write(b, d);
                b.add(y, distance_bits(d));
            }
        }
    }
}

fn length_bits(code: usize) -> usize {
    if code == 28 {
        0
    } else {
        (code / 4).saturating_sub(1)
    }
}
fn distance_bits(code: usize) -> usize {
    (code / 2).saturating_sub(1)
}

const WINDOW: usize = 32768;

// The oldest byte that Go still holds when it looks at `pos`. Its buffer is two
// windows long. It drops the first one when fewer than a longest match and a
// shortest one are left in the buffer and more input waits. So just after that
// a match reaches back less than a full window.
fn oldest(pos: usize, len: usize) -> usize {
    let used = pos.saturating_sub(2 * WINDOW - 262).div_ceil(WINDOW);
    let waiting = len.saturating_sub(2 * WINDOW).div_ceil(WINDOW);
    used.min(waiting) * WINDOW
}

// Only matches of four bytes or more enter the window, with a single byte of
// lazy lookahead. A match of `nice` bytes ends the search in `nice` places.
fn best(input: &[u8], chain: &[usize], pos: usize, nice: usize) -> (usize, usize) {
    let Some(&mut_start) = chain.get(pos) else {
        return (0, 0);
    };
    let mut at = mut_start;
    let mut found = (0, 0);
    let max = (input.len() - pos).min(258);
    let oldest = oldest(pos, input.len());
    for _ in 0..nice {
        if at == usize::MAX || at < oldest || pos - at > WINDOW {
            break;
        }
        let mut n = 0;
        while n < max && input[pos + n] == input[at + n] {
            n += 1;
        }
        if n > found.0 && (n > 4 || n == 4 && pos - at <= 4096) {
            found = (n, pos - at);
            if n >= max.min(nice) {
                break;
            }
        }
        at = chain[at];
    }
    found
}

pub fn compress(input: &[u8], level: Level) -> Vec<u8> {
    let nice = match level {
        Level::Archive => 32,
        Level::Default => 128,
    };
    let mut head = vec![usize::MAX; 1 << 17];
    let chain: Vec<_> = input
        .windows(4)
        .enumerate()
        .map(|(i, bytes)| {
            let word = u32::from_be_bytes(bytes.try_into().unwrap());
            let slot = word.wrapping_mul(0x1e35a7bd) >> 15;
            core::mem::replace(&mut head[slot as usize], i)
        })
        .collect();
    let mut b = Bits::default();
    let mut i = 0;
    while i < input.len() {
        let start = i;
        let mut block = Block::new();
        let mut held = 0;
        while i < input.len() && block.tokens.len() < 16384 {
            held = oldest(i + 1, input.len());
            let (n, offset) = best(input, &chain, i, nice);
            if n != 0 && (n >= 16 || best(input, &chain, i + 1, nice).0 <= n) {
                block.matched(n, offset);
                i += n;
            } else {
                block.literal(input[i] as usize);
                i += 1;
            }
        }
        block.flush(&mut b, (start >= held).then(|| &input[start..i]));
    }
    b.stored(&[], true);
    b.bytes
}
