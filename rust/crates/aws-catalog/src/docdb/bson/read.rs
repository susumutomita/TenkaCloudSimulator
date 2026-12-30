use super::*;

pub fn decode(data: &[u8]) -> Result<Doc> {
    let (doc, size) = document(data)?;
    if size != data.len() {
        return Err(corrupt());
    }
    Ok(doc)
}
pub fn document(data: &[u8]) -> Result<(Doc, usize)> {
    envelope(data, 0)
}

/// OP_MSG permits up to four enclosing command levels.
pub fn envelope(data: &[u8], extra: usize) -> Result<(Doc, usize)> {
    let mut cursor = Reader(data);
    let d = cursor.doc(DEPTH + extra.min(4))?;
    Ok((d, data.len() - cursor.0.len()))
}

struct Reader<'a>(&'a [u8]);
impl<'a> Reader<'a> {
    fn take(&mut self, n: usize) -> Result<&'a [u8]> {
        let (value, rest) = self.0.split_at_checked(n).ok_or_else(corrupt)?;
        self.0 = rest;
        Ok(value)
    }
    fn fixed<const N: usize>(&mut self) -> Result<[u8; N]> {
        self.take(N)?.try_into().map_err(|_| corrupt())
    }
    fn size(&mut self) -> Result<usize> {
        usize::try_from(i32::from_le_bytes(self.fixed()?)).map_err(|_| corrupt())
    }
    fn text(&mut self) -> Result<String> {
        let end = self.0.iter().position(|&b| b == 0).ok_or_else(corrupt)?;
        let bytes = self.take(end + 1)?;
        String::from_utf8(bytes[..end].to_vec()).map_err(|_| corrupt())
    }
    fn doc(&mut self, depth: usize) -> Result<Doc> {
        if depth == 0 {
            return Err(overflow());
        }
        let bytes = self.size()?.checked_sub(4).ok_or_else(corrupt)?;
        let mut body = Reader(self.take(bytes)?.strip_suffix(&[0]).ok_or_else(corrupt)?);
        let mut d = Doc::new();
        while !body.0.is_empty() {
            let [code] = body.fixed()?;
            let name = body.text()?;
            d.push((name, body.value(code, depth)?));
        }
        Ok(d)
    }
    fn value(&mut self, code: u8, depth: usize) -> Result<B> {
        Ok(match code {
            1 => B::Double(f64::from_le_bytes(self.fixed()?)),
            2 => {
                let size = self.size()?;
                let s = self.take(size)?.strip_suffix(&[0]).ok_or_else(corrupt)?;
                B::String(String::from_utf8(s.to_vec()).map_err(|_| corrupt())?)
            }
            3 => B::Doc(self.doc(depth - 1)?),
            4 => B::Array(self.doc(depth - 1)?.into_iter().map(|(_, v)| v).collect()),
            5 => {
                let size = self.size()?;
                let [sub] = self.fixed()?;
                B::Binary(sub, self.take(size)?.to_vec())
            }
            7 => B::Id(self.fixed()?),
            8 => B::Bool(match self.fixed()? {
                [0] => false,
                [1] => true,
                _ => return Err(corrupt()),
            }),
            9 => B::Date(i64::from_le_bytes(self.fixed()?)),
            10 => B::Null,
            11 => B::Regex(self.text()?, self.text()?),
            16 => B::Int(i32::from_le_bytes(self.fixed()?)),
            17 => B::Stamp(u64::from_le_bytes(self.fixed()?)),
            18 => B::Long(i64::from_le_bytes(self.fixed()?)),
            19 => {
                let low = u64::from_le_bytes(self.fixed()?);
                B::Decimal(u64::from_le_bytes(self.fixed()?), low)
            }
            127 => B::Max,
            255 => B::Min,
            _ => return Err(corrupt()),
        })
    }
}
