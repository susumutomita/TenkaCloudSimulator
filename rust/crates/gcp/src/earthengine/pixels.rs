//! Requests for the pixels of an image, and the part of it that they ask for.
use super::{
    algorithms::{near, whole},
    document::{Grid, decode},
    expression::{self, Graph},
    geotiff::{KNOWN_SYSTEMS, metres_per_unit},
    image::{self, Band, Budget},
    select::select,
    value::Value,
};
use crate::{
    front::{Result, unserved, wrong},
    message::{Fields, Kind},
};
use serde_json::{Map, Value as Json};

const MOST_SIDE: i64 = 32768;

const AFFINE: Fields = &[
    ("scaleX", Kind::Decimal),
    ("shearX", Kind::Decimal),
    ("translateX", Kind::Decimal),
    ("shearY", Kind::Decimal),
    ("scaleY", Kind::Decimal),
    ("translateY", Kind::Decimal),
];
const GRID: Fields = &[
    ("crsCode", Kind::Text),
    ("affineTransform", Kind::Object(AFFINE)),
    (
        "dimensions",
        Kind::Object(&[("width", Kind::Int32), ("height", Kind::Int32)]),
    ),
];
const EXPRESSION: Kind = Kind::Raw(|raw| match raw {
    "null" => Ok(()),
    raw => expression::read(raw).map(|_| ()),
});

/// ComputePixelsRequest and GetPixelsRequest.
pub struct PixelRequest {
    pub graph: Option<Graph>,
    format: String,
    bands: Vec<Value>,
    grid: Option<Map<String, Json>>,
}

fn graph(given: &Map<String, Json>) -> Option<Graph> {
    expression::read(given.get("expression")?.as_str()?).ok()
}

/// The expression of a ComputeValueRequest.
pub fn read_value(body: &[u8]) -> Result<Graph> {
    let given = decode(body, "ComputeValueRequest", &[("expression", EXPRESSION)])?;
    graph(&given).ok_or_else(|| wrong("expression is required."))
}

impl PixelRequest {
    pub fn read(body: &[u8], name: &str) -> Result<Self> {
        let mut given = decode(
            body,
            name,
            &[
                ("expression", EXPRESSION),
                ("fileFormat", Kind::Text),
                ("bandIds", Kind::List(&Kind::Text)),
                ("grid", Kind::Object(GRID)),
            ],
        )?;
        let bands = given.get("bandIds").and_then(Json::as_array);
        let bands = bands.into_iter().flatten().filter_map(Json::as_str);
        Ok(Self {
            graph: graph(&given),
            format: given
                .get("fileFormat")
                .and_then(Json::as_str)
                .unwrap_or_default()
                .into(),
            bands: bands.map(|id| Value::Text(id.into())).collect(),
            grid: match given.remove("grid") {
                Some(Json::Object(grid)) => Some(grid),
                _ => None,
            },
        })
    }

    pub fn check_format(&self) -> Result<()> {
        if self.format != "NPY" {
            return Err(unserved(
                "fileFormat must be NPY. The simulator writes no other format; without a fileFormat, Earth Engine makes a PNG picture.",
            ));
        }
        Ok(())
    }

    /// The pixels of bands in the requested part of their grid.
    pub fn render(&self, budget: &mut Budget<'_>, bands: &[Band]) -> Result<Vec<u8>> {
        let chosen;
        let bands = if self.bands.is_empty() {
            bands
        } else {
            chosen = select(budget, "bandIds", bands, &self.bands, None, false)?;
            &chosen
        };
        let native = bands.first().and_then(|band| band.grid.as_deref());
        let Some(grid) = &self.grid else {
            let native = native.ok_or_else(|| {
                wrong("An image of constants has no size of its own. The request needs a grid.")
            })?;
            return image::numpy(budget, bands, native, (0, 0));
        };
        let window = window(grid)?;
        let (mut column, mut row) = (0.0, 0.0);
        if let Some(native) = native {
            column = (window.translate_x - native.translate_x) / native.scale_x;
            row = (window.translate_y - native.translate_y) / native.scale_y;
            if window.crs != native.crs
                || !near(window.scale_x, native.scale_x)
                || !near(window.scale_y, native.scale_y)
                || !whole(column)
                || !whole(row)
            {
                return Err(wrong(format!(
                    "The grid must lie on the pixels of the image, {native}. The simulator does not reproject or rescale."
                )));
            }
        }
        let at = (column.round() as i64, row.round() as i64);
        image::numpy(budget, bands, &window, at)
    }
}

fn window(grid: &Map<String, Json>) -> Result<Grid> {
    let (Some(Json::String(crs)), Some(affine), Some(size)) = (
        grid.get("crsCode"),
        grid.get("affineTransform"),
        grid.get("dimensions"),
    ) else {
        return Err(wrong(
            "A grid needs crsCode, affineTransform and dimensions.",
        ));
    };
    let number = |name: &str| affine[name].as_f64().unwrap_or(0.0);
    let side = |name: &str| {
        size[name]
            .as_i64()
            .filter(|n| (1..=MOST_SIDE).contains(n))
            .map(|n| n as usize)
    };
    let (scale_x, scale_y) = (number("scaleX"), number("scaleY"));
    let straight = number("shearX") == 0.0 && number("shearY") == 0.0;
    let known = metres_per_unit(crs).is_some() && scale_x != 0.0 && scale_y != 0.0 && straight;
    let Some((width, height)) = side("width").zip(side("height")).filter(|_| known) else {
        return Err(wrong(format!(
            "A grid needs 1 to {MOST_SIDE} pixels on each side, a scale, no shear, and one of the systems {KNOWN_SYSTEMS}."
        )));
    };
    Ok(Grid {
        crs: crs.clone(),
        width,
        height,
        scale_x,
        scale_y,
        translate_x: number("translateX"),
        translate_y: number("translateY"),
    })
}
