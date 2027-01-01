//! Bands of pixels in a computation. A band is computed when something reads
//! it, and at most once.
use super::{
    document::{Document, Grid, Missing},
    geotiff::Sample,
};
use crate::front::{Result, wrong};
use serde_json::{Value as Json, json};
use std::{cell::OnceCell, rc::Rc};

/// A double holds every integer up to here exactly.
pub const MOST_EXACT: f64 = 9_007_199_254_740_992.0;
/// The bytes of pixels that one computation may read or compute.
const MOST_MEMORY: i64 = 64 << 20;
/// What a band takes of that beside its pixels.
pub const BAND_COST: i64 = 512;
/// The bytes of pixels in a reply.
const MOST_PIXELS: i64 = 4 << 20;

pub fn timed_out() -> crate::front::Fault {
    wrong("Computation timed out.")
}

/// What one computation may still use.
pub struct Budget<'a> {
    left: i64,
    stopped: &'a dyn Fn() -> bool,
}

impl<'a> Budget<'a> {
    pub fn new(stopped: &'a dyn Fn() -> bool) -> Self {
        Self {
            left: MOST_MEMORY,
            stopped,
        }
    }

    pub fn spend(&mut self, bytes: i64) -> Result<()> {
        self.left -= bytes;
        if self.left < 0 {
            return Err(wrong(format!(
                "User memory limit exceeded. A computation of the simulator can read and compute {} MiB of pixels.",
                MOST_MEMORY >> 20
            )));
        }
        Ok(())
    }

    pub fn tick(&self) -> Result<()> {
        if (self.stopped)() {
            Err(timed_out())
        } else {
            Ok(())
        }
    }
}

/// The type of the pixels of a band. An integer type has a range.
#[derive(Clone, Copy, PartialEq)]
pub enum Pixel {
    Integer(f64, f64),
    Float,
    Double,
}

impl Pixel {
    pub fn describe(self) -> Json {
        match self {
            Self::Integer(min, max) => {
                json!({"precision": "INT", "range": {"min": min, "max": max}})
            }
            Self::Float => json!({"precision": "FLOAT"}),
            Self::Double => json!({"precision": "DOUBLE"}),
        }
    }

    /// The smallest NumPy type that holds every value, and its bytes.
    fn numpy(self) -> (&'static str, usize) {
        let (min, max) = match self {
            Self::Float => return ("<f4", 4),
            Self::Double => return ("<f8", 8),
            Self::Integer(min, max) => (min, max),
        };
        for (unsigned, signed, size) in [("|u1", "|i1", 1), ("<u2", "<i2", 2), ("<u4", "<i4", 4)] {
            let span = f64::from(8 * size).exp2();
            if min >= 0.0 && max < span {
                return (unsigned, size as usize);
            }
            if min >= -span / 2.0 && max < span / 2.0 {
                return (signed, size as usize);
            }
        }
        ("<i8", 8)
    }
}

/// The values of a band from the top left. NaN marks a masked pixel.
#[derive(Clone)]
enum Plane {
    /// A band of a constant image has the same value everywhere.
    Even(f64),
    Cells(Rc<[f64]>),
}

impl Plane {
    fn at(&self, cell: usize) -> f64 {
        match self {
            Self::Even(value) => *value,
            Self::Cells(cells) => cells[cell],
        }
    }
}

#[derive(Clone, Copy, PartialEq)]
pub enum Operator {
    Add,
    Subtract,
    Multiply,
    Divide,
}

impl Operator {
    pub const ALL: [Self; 4] = [Self::Add, Self::Subtract, Self::Multiply, Self::Divide];

    pub fn name(self) -> &'static str {
        match self {
            Self::Add => "add",
            Self::Subtract => "subtract",
            Self::Multiply => "multiply",
            Self::Divide => "divide",
        }
    }

    pub fn of(self, x: f64, y: f64) -> f64 {
        match self {
            Self::Add => x + y,
            Self::Subtract => x - y,
            Self::Multiply => x * y,
            // As the function reference says.
            Self::Divide if y == 0.0 => 0.0,
            Self::Divide => x / y,
        }
    }

    fn pixel(self, a: Pixel, b: Pixel) -> Pixel {
        match (a, b) {
            (Pixel::Double, _) | (_, Pixel::Double) => Pixel::Double,
            (Pixel::Integer(a, b), Pixel::Integer(c, d)) if self != Self::Divide => {
                let ends = [self.of(a, c), self.of(a, d), self.of(b, c), self.of(b, d)];
                Pixel::Integer(
                    ends.into_iter().fold(f64::INFINITY, f64::min),
                    ends.into_iter().fold(f64::NEG_INFINITY, f64::max),
                )
            }
            _ => Pixel::Float,
        }
    }
}

#[derive(Clone, Copy)]
enum Work {
    Operator(Operator),
    NormalizedDifference,
}

impl Work {
    fn of(self, x: f64, y: f64) -> f64 {
        match self {
            Self::Operator(operator) => operator.of(x, y),
            // The function reference masks negative input. The quotient of two
            // zeros is undefined.
            Self::NormalizedDifference if x < 0.0 || y < 0.0 || x + y == 0.0 => f64::NAN,
            Self::NormalizedDifference => (x - y) / (x + y),
        }
    }
}

enum Source {
    Constant(f64),
    Stored {
        sample: &'static Sample,
        pixels: Rc<[u8]>,
        index: usize,
        gaps: Vec<f64>,
    },
    Pair {
        function: String,
        work: Work,
        left: Band,
        right: Band,
    },
}

struct Lazy {
    source: Source,
    plane: OnceCell<Plane>,
}

#[derive(Clone)]
pub struct Band {
    pub id: String,
    pub pixel: Pixel,
    /// None for a constant, which is everywhere. All bands of an image have
    /// the same.
    pub grid: Option<Rc<Grid>>,
    lazy: Rc<Lazy>,
}

impl Band {
    fn new(id: String, pixel: Pixel, grid: Option<Rc<Grid>>, source: Source) -> Self {
        let plane = OnceCell::new();
        let lazy = Rc::new(Lazy { source, plane });
        Self {
            id,
            pixel,
            grid,
            lazy,
        }
    }

    pub fn constant(id: String, value: f64) -> Self {
        let pixel = if value == value.trunc() && value.abs() <= MOST_EXACT {
            Pixel::Integer(value, value)
        } else {
            Pixel::Double
        };
        Self::new(id, pixel, None, Source::Constant(value))
    }

    fn read(&self, budget: &mut Budget<'_>) -> Result<Plane> {
        if let Some(plane) = self.lazy.plane.get() {
            return Ok(plane.clone());
        }
        let cells = self.grid.as_ref().map(|grid| grid.cells());
        let plane = match &self.lazy.source {
            Source::Constant(value) => Plane::Even(*value),
            Source::Stored {
                sample,
                pixels,
                index,
                gaps,
            } => {
                let cells = cells.unwrap_or_default();
                let raw = &pixels[index * cells * sample.size..];
                fill(budget, cells, |cell| {
                    let value = sample.read(&raw[cell * sample.size..]);
                    Ok(if gaps.contains(&value) {
                        f64::NAN
                    } else {
                        value
                    })
                })?
            }
            Source::Pair {
                function,
                work,
                left,
                right,
            } => {
                let (left, right) = (left.read(budget)?, right.read(budget)?);
                let value = |cell| {
                    let (x, y) = (left.at(cell), right.at(cell));
                    if x.is_nan() || y.is_nan() {
                        return Ok(f64::NAN);
                    }
                    let mut value = work.of(x, y);
                    if self.pixel == Pixel::Float {
                        value = f64::from(value as f32);
                    }
                    if value.is_infinite() {
                        return Err(wrong(format!(
                            "{function}: A pixel is too large for its type."
                        )));
                    }
                    Ok(value)
                };
                match cells {
                    None => Plane::Even(value(0)?),
                    Some(cells) => fill(budget, cells, value)?,
                }
            }
        };
        Ok(self.lazy.plane.get_or_init(|| plane).clone())
    }
}

fn fill(
    budget: &mut Budget<'_>,
    cells: usize,
    value: impl Fn(usize) -> Result<f64>,
) -> Result<Plane> {
    budget.spend(cells as i64 * 8)?;
    let mut out = Vec::with_capacity(cells);
    for cell in 0..cells {
        if cell & 0xffff == 0 {
            budget.tick()?;
        }
        out.push(value(cell)?);
    }
    Ok(Plane::Cells(out.into()))
}

/// The bands of a stored image.
pub fn stored(document: &Document, pixels: Vec<u8>) -> Option<Vec<Band>> {
    let sample = Sample::named(&document.kind)?;
    let grid = Rc::new(document.grid.clone()?);
    let pixels: Rc<[u8]> = pixels.into();
    let bands = document.bands.iter().enumerate().map(|(index, band)| {
        let gaps = band.missing.iter().map(|gap| sample.gap(gap.0)).collect();
        let pixels = pixels.clone();
        let source = Source::Stored {
            sample,
            pixels,
            index,
            gaps,
        };
        Band::new(band.id.clone(), sample.pixel, Some(grid.clone()), source)
    });
    Some(bands.collect())
}

/// Makes a band of two. Where one is masked, so is the result.
fn combine(
    budget: &mut Budget<'_>,
    function: &str,
    id: &str,
    (left, right): (&Band, &Band),
    pixel: Pixel,
    work: Work,
) -> Result<Band> {
    if let (Some(a), Some(b)) = (&left.grid, &right.grid)
        && a != b
    {
        return Err(wrong(format!(
            "{function}: The images have different pixel grids, and the simulator does not reproject."
        )));
    }
    if let Pixel::Integer(min, max) = pixel
        && max.max(-min) > MOST_EXACT
    {
        return Err(wrong(format!(
            "{function}: The result could be an integer beyond 2^53, which the simulator cannot compute exactly."
        )));
    }
    budget.spend(BAND_COST)?;
    let grid = left.grid.as_ref().or(right.grid.as_ref()).cloned();
    let source = Source::Pair {
        function: function.into(),
        work,
        left: left.clone(),
        right: right.clone(),
    };
    Ok(Band::new(id.into(), pixel, grid, source))
}

/// Applies an operator to the bands of two images, matched by their names or
/// else in their order.
pub fn operate(
    budget: &mut Budget<'_>,
    operator: Operator,
    a: &[Band],
    b: &[Band],
) -> Result<Vec<Band>> {
    let function = format!("Image.{}", operator.name());
    let pairs: Vec<(&str, &Band, &Band)> = if a.len() == b.len() {
        let named: Option<Vec<&Band>> = a
            .iter()
            .map(|band| b.iter().find(|other| other.id == band.id))
            .collect();
        let others = named.unwrap_or_else(|| b.iter().collect());
        a.iter()
            .zip(others)
            .map(|(band, other)| (band.id.as_str(), band, other))
            .collect()
    } else if let [other] = b {
        a.iter()
            .map(|band| (band.id.as_str(), band, other))
            .collect()
    } else if let [other] = a {
        b.iter()
            .map(|band| (band.id.as_str(), other, band))
            .collect()
    } else {
        return Err(wrong(format!(
            "{function}: One image has {} bands and the other {}. The numbers must be the same, or one image must have a single band.",
            a.len(),
            b.len()
        )));
    };
    pairs
        .into_iter()
        .map(|(id, a, b)| {
            let pixel = operator.pixel(a.pixel, b.pixel);
            combine(
                budget,
                &function,
                id,
                (a, b),
                pixel,
                Work::Operator(operator),
            )
        })
        .collect()
}

pub fn normalized_difference(budget: &mut Budget<'_>, a: &Band, b: &Band) -> Result<Band> {
    combine(
        budget,
        "Image.normalizedDifference",
        "nd",
        (a, b),
        Pixel::Float,
        Work::NormalizedDifference,
    )
}

/// Computes one value of the pixels of a region. The reference calls the mean
/// and the sum weighted: a pixel counts by its part in the region.
#[derive(Clone, Copy, PartialEq)]
pub enum Reducer {
    Mean,
    Sum,
    Min,
    Max,
    Count,
}

impl Reducer {
    pub const ALL: [Self; 5] = [Self::Mean, Self::Sum, Self::Min, Self::Max, Self::Count];

    pub fn name(self) -> &'static str {
        match self {
            Self::Mean => "mean",
            Self::Sum => "sum",
            Self::Min => "min",
            Self::Max => "max",
            Self::Count => "count",
        }
    }
}

/// A part of a grid, in its pixels.
#[derive(Clone, Copy)]
pub struct Window {
    pub left: f64,
    pub top: f64,
    pub right: f64,
    pub bottom: f64,
}

/// None when the region has no valid pixel.
pub fn reduce(
    budget: &mut Budget<'_>,
    reducer: Reducer,
    band: &Band,
    window: Window,
) -> Result<Option<f64>> {
    let plane = band.read(budget)?;
    let Window {
        left,
        top,
        right,
        bottom,
    } = window;
    let (width, height) = band
        .grid
        .as_ref()
        .map_or((0, 0), |grid| (grid.width, grid.height));
    let (mut count, mut weights, mut sum) = (0.0, 0.0, 0.0);
    let (mut low, mut high) = (f64::INFINITY, f64::NEG_INFINITY);
    let first = |edge: f64, size: usize| edge.floor().max(0.0).min(size as f64) as usize;
    for v in (first(top, height)..height).take_while(|v| (*v as f64) < bottom) {
        budget.tick()?;
        for u in (first(left, width)..width).take_while(|u| (*u as f64) < right) {
            let (x, y) = (u as f64, v as f64);
            let value = plane.at(v * width + u);
            let weight = if matches!(reducer, Reducer::Mean | Reducer::Sum) {
                // The guide: 8-bit weights, 0 below about 1/256 of the pixel.
                let part = (right.min(x + 1.0) - left.max(x)) * (bottom.min(y + 1.0) - top.max(y));
                (part * 256.0).floor().min(255.0) / 255.0
            } else {
                let (x, y) = (x + 0.5, y + 0.5);
                let inside = x >= left && x < right && y >= top && y < bottom;
                f64::from(u8::from(inside))
            };
            if value.is_nan() || weight <= 0.0 {
                continue;
            }
            count += 1.0;
            weights += weight;
            sum += weight * value;
            low = low.min(value);
            high = high.max(value);
        }
    }
    let value = match reducer {
        Reducer::Count => return Ok(Some(count)),
        _ if count == 0.0 => return Ok(None),
        Reducer::Mean => sum / weights,
        Reducer::Sum => sum,
        Reducer::Min => low,
        Reducer::Max => high,
    };
    if !value.is_finite() {
        return Err(wrong(
            "Image.reduceRegion: The result is too large for a double.",
        ));
    }
    Ok(Some(value))
}

/// The part of an image that window covers, as a structured NumPy array of
/// version 1.0. column and row are where it begins in the grid of the image.
/// Masked pixels are zeros.
pub fn numpy(
    budget: &mut Budget<'_>,
    bands: &[Band],
    window: &Grid,
    (column, row): (i64, i64),
) -> Result<Vec<u8>> {
    let types: Vec<_> = bands.iter().map(|band| band.pixel.numpy()).collect();
    let record: usize = types.iter().map(|(_, size)| size).sum();
    let total = record as i64 * window.width as i64 * window.height as i64;
    if total > MOST_PIXELS {
        return Err(wrong(format!(
            "The pixels take {total} bytes, more than the {MOST_PIXELS} of a request to the simulator."
        )));
    }
    budget.spend(total)?;
    let planes: Vec<Plane> = bands
        .iter()
        .map(|band| band.read(budget))
        .collect::<Result<_>>()?;
    let fields: Vec<String> = bands
        .iter()
        .zip(&types)
        .map(|(band, (kind, _))| format!("('{}', '{kind}')", band.id))
        .collect();
    let mut header = format!(
        "{{'descr': [{}], 'fortran_order': False, 'shape': ({}, {}), }}",
        fields.join(", "),
        window.height,
        window.width
    );
    header.push_str(&" ".repeat(63 - (10 + header.len()) % 64));
    header.push('\n');
    let mut out = Vec::with_capacity(10 + header.len() + total as usize);
    out.extend_from_slice(b"\x93NUMPY\x01\x00");
    out.extend_from_slice(
        &u16::try_from(header.len())
            .map_err(|e| e.to_string())?
            .to_le_bytes(),
    );
    out.extend_from_slice(header.as_bytes());
    for v in 0..window.height {
        budget.tick()?;
        for u in 0..window.width {
            let (x, y) = (column + u as i64, row + v as i64);
            for ((band, plane), (_, size)) in bands.iter().zip(&planes).zip(&types) {
                let value = match &band.grid {
                    None => plane.at(0),
                    Some(grid) => match (usize::try_from(x), usize::try_from(y)) {
                        (Ok(x), Ok(y)) if x < grid.width && y < grid.height => {
                            plane.at(y * grid.width + x)
                        }
                        _ => 0.0,
                    },
                };
                let value = if value.is_nan() { 0.0 } else { value };
                match band.pixel {
                    Pixel::Double => out.extend_from_slice(&value.to_le_bytes()),
                    Pixel::Float => out.extend_from_slice(&(value as f32).to_le_bytes()),
                    Pixel::Integer(..) => {
                        out.extend_from_slice(&(value as i64).to_le_bytes()[..*size]);
                    }
                }
            }
        }
    }
    Ok(out)
}

impl Sample {
    /// A value that marks missing data, as a pixel of this type holds it.
    fn gap(&self, value: f64) -> f64 {
        if self.pixel == Pixel::Float {
            f64::from(value as f32)
        } else {
            value
        }
    }
}

impl Missing {
    pub fn is_nan(&self) -> bool {
        self.0.is_nan()
    }
}
