use super::*;

pub fn encode(doc: &Doc) -> Result<Vec<u8>> {
    encode_limit(doc, 1 << 20)
}
pub fn encode_limit(doc: &Doc, limit: usize) -> Result<Vec<u8>> {
    write(doc, limit, DEPTH)
}
pub fn reply(doc: &Doc) -> Result<Vec<u8>> {
    write(doc, 4 << 20, DEPTH + 4)
}
fn write(doc: &Doc, limit: usize, depth: usize) -> Result<Vec<u8>> {
    let mut writer = Writer {
        data: Vec::new(),
        limit,
    };
    writer.doc(doc, depth)?;
    Ok(writer.data)
}

struct Writer {
    data: Vec<u8>,
    limit: usize,
}
impl Writer {
    fn append(&mut self, bytes: &[u8]) -> Result<()> {
        if bytes.len() > self.limit - self.data.len() {
            return Err(Error(
                17419,
                format!(
                    "A document is larger than the {} bytes that the simulator allows.",
                    self.limit
                ),
            ));
        }
        self.data.extend_from_slice(bytes);
        Ok(())
    }
    fn text(&mut self, s: &str) -> Result<()> {
        self.append(s.as_bytes())?;
        self.append(&[0])
    }
    fn begin(&mut self, left: usize) -> Result<usize> {
        if left == 0 {
            return Err(overflow());
        }
        let start = self.data.len();
        self.append(&[0; 4])?;
        Ok(start)
    }
    fn end(&mut self, start: usize) -> Result<()> {
        self.append(&[0])?;
        let size = (self.data.len() - start) as u32;
        self.data[start..start + 4].copy_from_slice(&size.to_le_bytes());
        Ok(())
    }
    fn doc(&mut self, d: &Doc, left: usize) -> Result<()> {
        let start = self.begin(left)?;
        for (k, v) in d {
            self.field(k, v, left - 1)?;
        }
        self.end(start)
    }
    fn field(&mut self, k: &str, v: &B, left: usize) -> Result<()> {
        let code = match v {
            B::None | B::Empty => return Err(corrupt()),
            B::Raw(_) => 3,
            _ => kind(v) as u8,
        };
        if k.contains('\0') {
            return Err(Error(
                2,
                "A field name must not contain a null character.".into(),
            ));
        }
        self.append(&[code])?;
        self.text(k)?;
        match v {
            B::Doc(d) => self.doc(d, left),
            B::Array(a) => {
                let start = self.begin(left)?;
                for (i, value) in a.iter().enumerate() {
                    self.field(&i.to_string(), value, left - 1)?;
                }
                self.end(start)
            }
            B::String(s) => {
                self.append(&((s.len() + 1) as u32).to_le_bytes())?;
                self.text(s)
            }
            B::Raw(bytes) => self.append(bytes),
            B::Bool(b) => self.append(&[u8::from(*b)]),
            B::Binary(t, data) => {
                self.append(&(data.len() as u32).to_le_bytes())?;
                self.append(&[*t])?;
                self.append(data)
            }
            B::Regex(p, o) => {
                self.text(p)?;
                self.text(o)
            }
            B::Int(i) => self.append(&i.to_le_bytes()),
            B::Long(i) | B::Date(i) => self.append(&i.to_le_bytes()),
            B::Double(f) => self.append(&f.to_le_bytes()),
            B::Id(bytes) => self.append(bytes),
            B::Stamp(n) => self.append(&n.to_le_bytes()),
            B::Decimal(high, low) => {
                self.append(&low.to_le_bytes())?;
                self.append(&high.to_le_bytes())
            }
            B::Min | B::Max | B::Null => Ok(()),
            B::None | B::Empty => Err(corrupt()),
        }
    }
}
