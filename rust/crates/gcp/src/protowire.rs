//! Borrowed protobuf fields embedded in Google JSON requests.
//! Preserve wire order and the raw bytes even for numeric fields.
#[derive(Debug, PartialEq, Eq)]
pub struct Malformed;

impl std::fmt::Display for Malformed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("malformed protocol buffer")
    }
}
impl std::error::Error for Malformed {}

#[derive(Debug, PartialEq, Eq)]
pub struct Element<'a> {
    pub number: u64,
    pub wire: u8,
    pub value: u64,
    pub data: &'a [u8],
}

fn varint(buf: &mut &[u8]) -> Result<u64, Malformed> {
    let mut n = 0;
    for shift in (0..=63).step_by(7) {
        let (&byte, rest) = buf.split_first().ok_or(Malformed)?;
        if shift == 63 && byte > 1 {
            return Err(Malformed);
        }
        *buf = rest;
        n |= u64::from(byte & 127) << shift;
        if byte < 128 {
            return Ok(n);
        }
    }
    Err(Malformed)
}

pub fn each<'a, E: From<Malformed>>(
    mut buf: &'a [u8],
    mut visit: impl FnMut(Element<'a>) -> Result<(), E>,
) -> Result<(), E> {
    while !buf.is_empty() {
        let key = varint(&mut buf)?;
        let number = key >> 3;
        if number == 0 {
            return Err(Malformed.into());
        }
        let wire = (key & 7) as u8;
        let mut value = 0;
        let data = if wire == 0 {
            let start = buf;
            value = varint(&mut buf)?;
            &start[..start.len() - buf.len()]
        } else {
            let size = match wire {
                1 => 8,
                2 => usize::try_from(varint(&mut buf)?).map_err(|_| Malformed)?,
                5 => 4,
                _ => return Err(Malformed.into()),
            };
            let (data, rest) = buf.split_at_checked(size).ok_or(Malformed)?;
            buf = rest;
            data
        };
        visit(Element {
            number,
            wire,
            value,
            data,
        })?;
    }
    Ok(())
}

impl Element<'_> {
    pub fn numbers<E: From<Malformed>>(
        &self,
        mut visit: impl FnMut(u64) -> Result<(), E>,
    ) -> Result<(), E> {
        match self.wire {
            0 => visit(self.value),
            2 => {
                let mut packed = self.data;
                while !packed.is_empty() {
                    visit(varint(&mut packed)?)?;
                }
                Ok(())
            }
            _ => Err(Malformed.into()),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn packed_and_unpacked_in_order_with_checked_lengths() {
        let mut numbers = Vec::new();
        each(&[8, 150, 1, 10, 3, 1, 128, 1, 10, 0], |e| {
            e.numbers(|n| {
                numbers.push(n);
                Ok::<_, Malformed>(())
            })
        })
        .unwrap();
        assert_eq!(numbers, [150, 1, 128]);
        for bad in [
            &[0][..],
            &[8, 128],
            &[9, 1],
            &[10, 1],
            &[11],
            &[13, 1],
            &[8, 255, 255, 255, 255, 255, 255, 255, 255, 255, 2],
        ] {
            assert_eq!(each(bad, |_| Ok::<_, Malformed>(())), Err(Malformed));
        }
        assert_eq!(
            each(&[10, 1, 128], |e| e.numbers(|_| Ok::<_, Malformed>(()))),
            Err(Malformed)
        );
    }
}
