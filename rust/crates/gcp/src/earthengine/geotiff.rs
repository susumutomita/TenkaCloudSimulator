//! Classic, uncompressed GeoTIFFs of one image in strips. Every other form is
//! refused with its reason.
use super::{
    document::{Grid, Missing},
    image::Pixel,
};
use std::collections::BTreeMap;

/// The simulated Cloud Storage holds objects of 1 MiB.
pub const MOST_OBJECT: usize = 1 << 20;
const MOST_SIDE: usize = 8192;
/// Even strips of one sample leave room for no more offsets and lengths.
const MOST_VALUES: u64 = 1 << 18;
pub const MOST_BANDS: usize = 32;

/// A pixel type of a source file, with BitsPerSample and SampleFormat of TIFF.
pub struct Sample {
    pub name: &'static str,
    pub size: usize,
    pub pixel: Pixel,
    form: u8,
}

const fn integer(name: &'static str, size: usize, min: f64, max: f64) -> Sample {
    Sample {
        name,
        size,
        pixel: Pixel::Integer(min, max),
        form: if min < 0.0 { 2 } else { 1 },
    }
}

static SAMPLES: [Sample; 8] = [
    integer("UINT8", 1, 0.0, 255.0),
    integer("INT8", 1, -128.0, 127.0),
    integer("UINT16", 2, 0.0, 65535.0),
    integer("INT16", 2, -32768.0, 32767.0),
    integer("UINT32", 4, 0.0, 4294967295.0),
    integer("INT32", 4, -2147483648.0, 2147483647.0),
    Sample {
        name: "FLOAT",
        size: 4,
        pixel: Pixel::Float,
        form: 3,
    },
    Sample {
        name: "DOUBLE",
        size: 8,
        pixel: Pixel::Double,
        form: 3,
    },
];

impl Sample {
    pub fn named(name: &str) -> Option<&'static Self> {
        SAMPLES.iter().find(|sample| sample.name == name)
    }

    /// The first value of raw, in little endian.
    pub fn read(&self, raw: &[u8]) -> f64 {
        let mut bytes = [0; 8];
        bytes[..self.size].copy_from_slice(&raw[..self.size]);
        let bits = u64::from_le_bytes(bytes);
        match self.pixel {
            Pixel::Double => f64::from_bits(bits),
            Pixel::Float => f32::from_bits(bits as u32).into(),
            Pixel::Integer(min, _) if min < 0.0 => {
                let unused = 64 - 8 * self.size;
                ((bits << unused) as i64 >> unused) as f64
            }
            Pixel::Integer(..) => bits as f64,
        }
    }
}

/// What a file holds.
pub struct Source {
    pub grid: Grid,
    pub sample: &'static Sample,
    pub bands: usize,
    pub nodata: Vec<Missing>,
    /// In the form of the stored assets.
    pub pixels: Vec<u8>,
}

/// The TIFF tags that are read.
const TAGS: [(u16, &str); 18] = [
    (256, "ImageWidth"),
    (257, "ImageLength"),
    (258, "BitsPerSample"),
    (259, "Compression"),
    (266, "FillOrder"),
    (273, "StripOffsets"),
    (274, "Orientation"),
    (277, "SamplesPerPixel"),
    (278, "RowsPerStrip"),
    (279, "StripByteCounts"),
    (284, "PlanarConfiguration"),
    (317, "Predictor"),
    (338, "ExtraSamples"),
    (339, "SampleFormat"),
    (33550, "ModelPixelScale"),
    (33922, "ModelTiepoint"),
    (34735, "GeoKeyDirectory"),
    (42113, "GDAL_NODATA"),
];
/// These cannot change a pixel or its place. Any other tag is refused, because
/// it might.
const INFORMATIVE: [u16; 22] = [
    254, 262, 269, 270, 271, 272, 280, 281, 282, 283, 285, 296, 305, 306, 315, 316, 340, 341,
    33432, 34736, 34737, 42112,
];

fn tag_name(tag: u16) -> Option<&'static str> {
    TAGS.iter()
        .find(|(known, _)| *known == tag)
        .map(|(_, name)| *name)
}

pub const KNOWN_SYSTEMS: &str = "EPSG:4326, EPSG:3857 and EPSG:32601 to 32660 and 32701 to 32760";

/// The length of a unit of a reference system that the simulator knows, at its
/// point of true scale: WGS 84 in degrees, and Web Mercator and the UTM zones
/// on WGS 84 in metres.
pub fn metres_per_unit(crs: &str) -> Option<f64> {
    let code = crs.strip_prefix("EPSG:")?;
    if code == "4326" {
        return Some(std::f64::consts::PI / 180.0 * 6_378_137.0);
    }
    let zone = code
        .strip_prefix("326")
        .or_else(|| code.strip_prefix("327"))
        .filter(|zone| zone.len() == 2 && zone.bytes().all(|b| b.is_ascii_digit()))
        .and_then(|zone| zone.parse::<u8>().ok());
    (code == "3857" || zone.is_some_and(|zone| (1..=60).contains(&zone))).then_some(1.0)
}

type Result<T> = std::result::Result<T, String>;

struct Tiff<'a> {
    data: &'a [u8],
    big: bool,
    tags: BTreeMap<u16, Vec<f64>>,
    text: BTreeMap<u16, String>,
}

pub fn read(data: &[u8]) -> Result<Source> {
    let big = match data.get(..8) {
        None => return Err("it is not a TIFF file".into()),
        Some([b'I', b'I', b'*', 0, ..]) => false,
        Some([b'M', b'M', 0, b'*', ..]) => true,
        Some(_) => return Err("it is not a classic TIFF file".into()),
    };
    let mut tiff = Tiff {
        data,
        big,
        tags: BTreeMap::new(),
        text: BTreeMap::new(),
    };
    tiff.directory()?;
    let grid = tiff.place()?;
    tiff.samples(grid)
}

impl<'a> Tiff<'a> {
    /// A whole number or the bits of one, in the order of the file.
    fn number(&self, raw: &[u8]) -> u64 {
        let join = |n, b: &u8| n << 8 | u64::from(*b);
        if self.big {
            raw.iter().fold(0, join)
        } else {
            raw.iter().rev().fold(0, join)
        }
    }

    fn slice(&self, at: u64, bytes: u64) -> Result<&'a [u8]> {
        let range = || {
            let from = usize::try_from(at).ok()?;
            self.data
                .get(from..from.checked_add(usize::try_from(bytes).ok()?)?)
        };
        range().ok_or_else(|| "the file ends before its data".into())
    }

    fn directory(&mut self) -> Result<()> {
        let at = self.number(&self.data[4..8]);
        let count = self.number(self.slice(at, 2)?);
        let entries = self.slice(at + 2, count * 12 + 4)?;
        let (entries, next) = entries.split_at(entries.len() - 4);
        if self.number(next) != 0 {
            return Err("it has more than one image, such as an overview or a mask".into());
        }
        let mut total = 0;
        for entry in entries.as_chunks::<12>().0 {
            let tag = self.number(&entry[..2]) as u16;
            let (kind, values) = (self.number(&entry[2..4]), self.number(&entry[4..8]));
            if INFORMATIVE.contains(&tag) {
                continue;
            }
            if (322..=325).contains(&tag) {
                return Err("it is stored in tiles, and only strips are supported".into());
            }
            let size = match kind {
                1 | 2 => 1,
                3 => 2,
                4 => 4,
                12 => 8,
                _ => 0,
            };
            let seen = self.tags.contains_key(&tag) || self.text.contains_key(&tag);
            let (real, text) = (matches!(tag, 33550 | 33922), tag == 42113);
            if tag_name(tag).is_none()
                || seen
                || size == 0
                || real != (kind == 12)
                || text != (kind == 2)
            {
                return Err(format!(
                    "its TIFF tag {tag} is not supported, appears twice or has another type"
                ));
            }
            total += values;
            if total > MOST_VALUES {
                return Err("its directory holds too many values".into());
            }
            let bytes = values * size;
            let raw = if bytes > 4 {
                self.slice(self.number(&entry[8..]), bytes)?
            } else {
                &entry[8..8 + bytes as usize]
            };
            if text {
                let raw = String::from_utf8_lossy(raw);
                self.text.insert(tag, raw.trim_end_matches('\0').into());
                continue;
            }
            let list = raw.chunks_exact(size as usize).map(|raw| {
                let number = self.number(raw);
                if real {
                    f64::from_bits(number)
                } else {
                    number as f64
                }
            });
            let list = list.collect();
            self.tags.insert(tag, list);
        }
        Ok(())
    }

    fn list(&self, tag: u16) -> &[f64] {
        self.tags.get(&tag).map_or(&[], Vec::as_slice)
    }

    /// The value of a tag, which must be the same if it has several.
    fn one(&self, tag: u16, absent: f64) -> Result<f64> {
        let list = self.list(tag);
        let Some(first) = list.first() else {
            return Ok(absent);
        };
        if list.iter().any(|value| value != first) {
            let name = tag_name(tag).unwrap_or_default();
            return Err(format!("its bands differ in {name}"));
        }
        Ok(*first)
    }

    fn place(&self) -> Result<Grid> {
        let (width, height) = (self.one(256, 0.0), self.one(257, 0.0));
        let side = |n: Result<f64>| {
            n.ok()
                .filter(|n| (1.0..=MOST_SIDE as f64).contains(n))
                .ok_or_else(|| format!("its width and height must be 1 to {MOST_SIDE} pixels"))
        };
        let (width, height) = (side(width)?, side(height)?);
        let (&[x, y, _], &[u, v, _, east, north, _]) = (self.list(33550), self.list(33922)) else {
            return Err("it is not placed by one ModelTiepoint and a ModelPixelScale".into());
        };
        if !(x > 0.0 && y > 0.0) {
            return Err("it is not placed by one ModelTiepoint and a ModelPixelScale".into());
        }
        let mut grid = Grid {
            crs: String::new(),
            width: width as usize,
            height: height as usize,
            scale_x: x,
            scale_y: -y,
            translate_x: east - u * x,
            translate_y: north - v * -y,
        };
        let ends = [
            grid.translate_x,
            grid.translate_y,
            grid.translate_x + width * grid.scale_x,
            grid.translate_y + height * grid.scale_y,
        ];
        if !ends.iter().all(|end| end.is_finite()) {
            return Err("its place is not finite".into());
        }
        let mut keys = BTreeMap::new();
        for entry in self
            .list(34735)
            .get(4..)
            .unwrap_or_default()
            .as_chunks::<4>()
            .0
        {
            // The value is in the entry itself.
            if entry[1] == 0.0 {
                keys.insert(entry[0] as i64, entry[3] as i64);
            }
        }
        let key = |id| keys.get(&id).copied().unwrap_or(0);
        // GTModelTypeGeoKey tells whether ProjectedCSTypeGeoKey or
        // GeographicTypeGeoKey holds the system.
        let model = key(1024);
        grid.crs = format!("EPSG:{}", key(if model == 1 { 3072 } else { 2048 }));
        if metres_per_unit(&grid.crs).is_none() || !matches!(model, 1 | 2) {
            return Err(format!(
                "its reference system is not one of {KNOWN_SYSTEMS}"
            ));
        }
        // GeogAngularUnits and ProjLinearUnits, if they are given.
        if !matches!(key(2054), 0 | 9102) || !matches!(key(3076), 0 | 9001) {
            return Err("its units are not degrees and metres".into());
        }
        if key(1025) == 2 {
            return Err(
                "its raster type is PixelIsPoint, and only PixelIsArea is supported".into(),
            );
        }
        Ok(grid)
    }

    fn samples(&self, grid: Grid) -> Result<Source> {
        for tag in [259, 266, 274, 317] {
            let got = self.one(tag, 1.0).unwrap_or(0.0);
            if got != 1.0 {
                return Err(format!(
                    "its {} is {got}. Only an uncompressed file without a predictor, stored from the top left, is supported",
                    tag_name(tag).unwrap_or_default()
                ));
            }
        }
        let bands = self.one(277, 1.0).unwrap_or(0.0);
        let bits = self.one(258, 1.0)?;
        let form = self.one(339, 1.0)?;
        let sample = SAMPLES
            .iter()
            .find(|sample| (8 * sample.size) as f64 == bits && f64::from(sample.form) == form)
            .ok_or_else(|| {
                format!("its samples have {bits} bits and the SampleFormat {form}, which are not supported")
            })?;
        if self.list(338).iter().any(|extra| *extra != 0.0) {
            return Err("it has an alpha band".into());
        }
        if !(1.0..=MOST_BANDS as f64).contains(&bands) {
            return Err(format!("it must have 1 to {MOST_BANDS} bands"));
        }
        let planar = self.one(284, 1.0).unwrap_or(0.0);
        if planar != 1.0 && planar != 2.0 {
            return Err("its PlanarConfiguration is not supported".into());
        }
        let bands = bands as usize;
        let total = grid.cells() * bands * sample.size;
        if total > MOST_OBJECT {
            return Err(format!(
                "its pixels take {total} bytes, more than {MOST_OBJECT}"
            ));
        }
        let pixels = self.strips(&grid, bands, sample.size, planar == 2.0)?;
        let nodata = match self.text.get(&42113) {
            None => vec![],
            Some(text) => {
                let value = text.trim().parse().ok().filter(|n: &f64| !n.is_infinite());
                vec![Missing(
                    value.ok_or("its GDAL_NODATA is not a finite number or nan")?,
                )]
            }
        };
        Ok(Source {
            grid,
            sample,
            bands,
            nodata,
            pixels,
        })
    }

    /// Copies the samples of every strip to their place.
    fn strips(&self, grid: &Grid, bands: usize, size: usize, planar: bool) -> Result<Vec<u8>> {
        let rows = self.one(278, grid.height as f64).unwrap_or(0.0);
        if rows < 1.0 {
            return Err("its RowsPerStrip is 0".into());
        }
        let rows = rows.min(grid.height as f64) as usize;
        // together are the bands of one strip.
        let (planes, together) = if planar { (bands, 1) } else { (1, bands) };
        let per_plane = grid.height.div_ceil(rows);
        let (offsets, counts) = (self.list(273), self.list(279));
        if offsets.len() != planes * per_plane || counts.len() != offsets.len() {
            return Err("its list of strips does not fit its size".into());
        }
        let cells = grid.cells();
        let mut out = vec![0; cells * bands * size];
        for (strip, (offset, count)) in offsets.iter().zip(counts).enumerate() {
            let first = strip % per_plane * rows;
            let samples = rows.min(grid.height - first) * grid.width * together;
            if *count != (samples * size) as f64 {
                return Err("the length of a strip does not fit its size".into());
            }
            let raw = self.slice(*offset as u64, (samples * size) as u64)?;
            for (i, sample) in raw.chunks_exact(size).enumerate() {
                let band = strip / per_plane + i % together;
                let cell = first * grid.width + i / together;
                let to = &mut out[(band * cells + cell) * size..][..size];
                to.copy_from_slice(sample);
                if self.big {
                    to.reverse();
                }
            }
        }
        Ok(out)
    }
}

impl Source {
    /// The pixels of a band. Values that no pixel can have are refused, unless
    /// they mark missing data.
    pub fn band(&self, index: usize, missing: &[Missing]) -> Result<&[u8]> {
        let size = self.grid.cells() * self.sample.size;
        let raw = &self.pixels[index * size..][..size];
        let nan = missing.iter().any(Missing::is_nan);
        let bad = |raw| {
            let value = self.sample.read(raw);
            value.is_infinite() || value.is_nan() && !nan
        };
        if raw.chunks_exact(self.sample.size).any(bad) {
            return Err(format!(
                "the band at index {index} has a pixel that is not a finite number and is not marked as missing data"
            ));
        }
        Ok(raw)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// 4 by 2 pixels of 10 metres in UTM zone 54N, big endian, with two
    /// interleaved UINT16 bands and 0 as the nodata value. change replaces the
    /// entry of a tag: the tag, its type, the number of values and the field.
    fn file(change: Option<(u16, [u16; 2], u32, [u8; 4])>) -> Vec<u8> {
        fn shorts(list: &[u16]) -> Vec<u8> {
            list.iter().flat_map(|n| n.to_be_bytes()).collect()
        }
        fn reals(list: &[f64]) -> Vec<u8> {
            list.iter().flat_map(|n| n.to_be_bytes()).collect()
        }
        let samples: Vec<u16> = (0..16).collect();
        let after = 8 + 2 + 11 * 12 + 4;
        // The strip lies in the data of an informative tag.
        let tags: [(u16, u16, Vec<u8>); 11] = [
            (270, 3, shorts(&samples)),
            (273, 4, u32::to_be_bytes(after).into()),
            (256, 3, shorts(&[4])),
            (257, 3, shorts(&[2])),
            (258, 3, shorts(&[16, 16])),
            (277, 3, shorts(&[2])),
            (279, 4, 32u32.to_be_bytes().into()),
            (33550, 12, reals(&[10.0, 10.0, 0.0])),
            (33922, 12, reals(&[0.0, 0.0, 0.0, 500000.0, 4000000.0, 0.0])),
            (
                34735,
                3,
                shorts(&[1, 1, 0, 2, 1024, 0, 1, 1, 3072, 0, 1, 32654]),
            ),
            (42113, 2, b"0\0".into()),
        ];
        let (mut out, mut data) = (b"MM\0*\0\0\0\x08\0\x0b".to_vec(), vec![]);
        for (tag, kind, raw) in tags {
            if let Some((_, [tag, kind], count, field)) = change.filter(|c| c.0 == tag) {
                out.extend(
                    [
                        shorts(&[tag, kind]),
                        count.to_be_bytes().into(),
                        field.into(),
                    ]
                    .concat(),
                );
                continue;
            }
            let size = match kind {
                2 => 1,
                3 => 2,
                4 => 4,
                _ => 8,
            };
            out.extend(shorts(&[tag, kind]));
            out.extend((raw.len() as u32 / size).to_be_bytes());
            if raw.len() > 4 {
                out.extend((after + data.len() as u32).to_be_bytes());
                data.extend(raw);
            } else {
                out.extend([raw, vec![0; 4]].concat()[..4].iter());
            }
        }
        out.extend([0; 4]);
        [out, data].concat()
    }

    #[test]
    fn only_a_plain_file_with_a_known_place_is_an_image() {
        let source = read(&file(None)).unwrap();
        assert_eq!((source.bands, source.sample.name), (2, "UINT16"));
        let band = source.band(1, &[]).unwrap();
        let values: Vec<_> = band.chunks(2).map(|raw| source.sample.read(raw)).collect();
        assert_eq!(values, [1.0, 3.0, 5.0, 7.0, 9.0, 11.0, 13.0, 15.0]);
        for (change, want) in [
            (
                (257, [256, 3], 1, [0, 4, 0, 0]),
                "its TIFF tag 256 is not supported, appears twice",
            ),
            (
                (277, [999, 3], 1, [0, 2, 0, 0]),
                "its TIFF tag 999 is not supported",
            ),
            ((277, [322, 3], 1, [0, 2, 0, 0]), "it is stored in tiles"),
            (
                (277, [277, 3], 1 << 31, [0, 2, 0, 0]),
                "its directory holds too many values",
            ),
            (
                (256, [256, 3], 1, [0; 4]),
                "its width and height must be 1 to",
            ),
            (
                (33550, [269, 2], 1, [0; 4]),
                "it is not placed by one ModelTiepoint",
            ),
            (
                (270, [259, 3], 1, [0, 5, 0, 0]),
                "its Compression is 5. Only an uncompressed",
            ),
            (
                (258, [258, 3], 1, [0, 64, 0, 0]),
                "its samples have 64 bits and the SampleFormat 1",
            ),
            ((270, [338, 3], 1, [0, 2, 0, 0]), "it has an alpha band"),
            (
                (277, [277, 3], 1, [0, 33, 0, 0]),
                "it must have 1 to 32 bands",
            ),
            (
                (270, [284, 3], 1, [0, 3, 0, 0]),
                "its PlanarConfiguration is not supported",
            ),
            ((270, [278, 3], 1, [0; 4]), "its RowsPerStrip is 0"),
            (
                (270, [278, 3], 1, [0, 1, 0, 0]),
                "its list of strips does not fit its size",
            ),
            (
                (279, [279, 4], 1, [0, 0, 0, 31]),
                "the length of a strip does not fit its size",
            ),
            (
                (42113, [42113, 2], 2, [b'x', 0, 0, 0]),
                "its GDAL_NODATA is not a finite number",
            ),
        ] {
            let got = read(&file(Some(change))).err().unwrap_or_default();
            assert!(got.starts_with(want), "{got}, want {want}");
        }
        assert_eq!(
            read(&file(None)[..60]).err().unwrap(),
            "the file ends before its data"
        );
    }
}
