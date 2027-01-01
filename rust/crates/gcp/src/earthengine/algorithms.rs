//! The functions of an expression. Their names, arguments and types are those
//! of the official function reference, in its order: a client passes arguments
//! by position.
use super::{
    document::{asset_name, clip, quote},
    expression::Computation,
    geotiff::{KNOWN_SYSTEMS, metres_per_unit},
    image::{self, BAND_COST, Band, Operator, Reducer, Window},
    select::{MOST_COMPUTED, select},
    value::Value,
};
use crate::front::{Fault, Result, unserved, wrong};
use serde_json::{Value as Json, json};
use std::{collections::BTreeMap, rc::Rc, sync::LazyLock};

/// A region with edges along the axes of its reference system.
pub struct Region {
    crs: Rc<str>,
    west: f64,
    south: f64,
    east: f64,
    north: f64,
}

/// A type of the reference.
#[derive(Clone, Copy)]
enum Kind {
    Boolean,
    ErrorMargin,
    Float,
    Floats,
    Geometry,
    Image,
    Integer,
    Long,
    Number,
    Object,
    Objects,
    Projection,
    Reducer,
    Text,
    Texts,
}

impl Kind {
    fn name(self) -> &'static str {
        match self {
            Self::Boolean => "Boolean",
            Self::ErrorMargin => "ErrorMargin",
            Self::Float => "Float",
            Self::Floats => "List<Float>",
            Self::Geometry => "Geometry",
            Self::Image => "Image<unknown bands>",
            Self::Integer => "Integer",
            Self::Long => "Long",
            Self::Number => "Number",
            Self::Object => "Object",
            Self::Objects => "List<Object>",
            Self::Projection => "Projection",
            Self::Reducer => "Reducer",
            Self::Text => "String",
            Self::Texts => "List<String>",
        }
    }

    fn accepts(self, value: &Value) -> bool {
        let every = |fits: fn(&Value) -> bool| value.list().is_some_and(|l| l.iter().all(fits));
        match self {
            Self::Boolean => matches!(value, Value::Flag(_)),
            Self::Float | Self::Long | Self::Number => value.number().is_some(),
            Self::Floats => every(|value| value.number().is_some()),
            Self::Geometry => matches!(value, Value::Region(_)),
            Self::Image => matches!(value, Value::Image(_)),
            Self::Object => true,
            Self::Objects => every(|value| !matches!(value, Value::Null)),
            Self::Projection => matches!(value, Value::Projection(_)),
            Self::Reducer => matches!(value, Value::Reducer(_)),
            Self::Text => value.text().is_some(),
            Self::Texts => every(|value| value.text().is_some()),
            // Only fixed arguments have these.
            Self::ErrorMargin | Self::Integer => false,
        }
    }
}

/// What an argument means when it is missing.
#[derive(Clone, Copy)]
enum Absent {
    /// It is required.
    Refused,
    Unnamed,
    Flag(bool),
    Number(f64),
}

impl Absent {
    fn is(self, value: &Value) -> bool {
        match (self, value) {
            (Self::Flag(a), Value::Flag(b)) => a == *b,
            (Self::Number(a), Value::Number(b)) => a == *b,
            _ => false,
        }
    }
}

#[derive(Clone, Copy)]
struct Argument {
    name: &'static str,
    kind: Kind,
    absent: Absent,
    /// The simulator refuses every other value than the absent one.
    fixed: bool,
    description: &'static str,
}

const fn required(name: &'static str, kind: Kind, description: &'static str) -> Argument {
    optional(name, kind, Absent::Refused, description)
}

const fn optional(
    name: &'static str,
    kind: Kind,
    absent: Absent,
    description: &'static str,
) -> Argument {
    Argument {
        name,
        kind,
        absent,
        fixed: false,
        description,
    }
}

const fn fixed(
    name: &'static str,
    kind: Kind,
    absent: Absent,
    description: &'static str,
) -> Argument {
    let argument = optional(name, kind, absent, description);
    Argument {
        fixed: true,
        ..argument
    }
}

#[derive(Clone, Copy)]
enum Run {
    Function(fn(&mut Computation<'_>, Arguments<'_>) -> Result<Value>),
    Numbers(Operator),
    Images(Operator),
    Reducer(Reducer),
}

pub struct Algorithm {
    name: String,
    returns: &'static str,
    description: String,
    arguments: Vec<Argument>,
    run: Run,
}

/// The arguments of a call after their types were checked.
#[derive(Clone, Copy)]
struct Arguments<'a>(&'a BTreeMap<String, Value>);

impl<'a> Arguments<'a> {
    fn get(self, name: &str) -> Option<&'a Value> {
        self.0.get(name)
    }
    fn number(self, name: &str) -> Option<f64> {
        self.get(name)?.number()
    }
    fn list(self, name: &str) -> Option<&'a [Value]> {
        self.get(name)?.list()
    }
    fn projection(self, name: &str) -> Option<&'a Rc<str>> {
        match self.get(name)? {
            Value::Projection(crs) => Some(crs),
            _ => None,
        }
    }
    fn image(self, name: &str) -> Result<&'a [Band]> {
        match self.get(name) {
            Some(Value::Image(bands)) => Ok(bands),
            _ => Err(unchecked()),
        }
    }
}

fn unchecked() -> Fault {
    "an argument was not checked".into()
}

const IMAGE: Argument = required("input", Kind::Image, "The image.");
const GEODESIC: Argument = optional(
    "geodesic",
    Kind::Boolean,
    Absent::Unnamed,
    "Must be false: the edges are straight in the reference system. The reference has true as the default for numbers.",
);
const SYSTEM: Argument = optional(
    "crs",
    Kind::Projection,
    Absent::Unnamed,
    "The reference system of the coordinates, EPSG:4326 by default.",
);
const EVEN_ODD: Argument = optional(
    "evenOdd",
    Kind::Boolean,
    Absent::Flag(true),
    "Changes nothing for a rectangle.",
);

type Row = (
    &'static str,
    &'static str,
    &'static str,
    &'static [Argument],
    fn(&mut Computation<'_>, Arguments<'_>) -> Result<Value>,
);

const FUNCTIONS: [Row; 9] = [
    (
        "Image.load",
        "Image<unknown bands>",
        "Returns a stored image of the project.",
        &[
            required("id", Kind::Text, "The name of the asset."),
            fixed(
                "version",
                Kind::Long,
                Absent::Number(-1.0),
                "The version. The simulator keeps only the latest, -1.",
            ),
        ],
        load,
    ),
    (
        "Image.constant",
        "Image<unknown bands>",
        "Makes an image that has the same value everywhere.",
        &[required(
            "value",
            Kind::Object,
            "A number, or a list with a number for each band.",
        )],
        constant,
    ),
    (
        "Image.select",
        "Image<unknown bands>",
        "Selects bands and renames them on request.",
        &[
            IMAGE,
            required(
                "bandSelectors",
                Kind::Objects,
                "Names, RE2 expressions or indices of bands.",
            ),
            optional(
                "newNames",
                Kind::Texts,
                Absent::Unnamed,
                "A name for each selected band.",
            ),
        ],
        |c, a| {
            let (bands, names) = (a.image("input")?, a.list("newNames"));
            let selectors = a.list("bandSelectors").ok_or_else(unchecked)?;
            let chosen = select(&mut c.budget, "Image.select", bands, selectors, names, true)?;
            Ok(Value::Image(Rc::new(chosen)))
        },
    ),
    (
        "Image.normalizedDifference",
        "Image<unknown bands>",
        "Computes (first - second) / (first + second) of two bands. Pixels with a negative input are masked.",
        &[
            IMAGE,
            optional(
                "bandNames",
                Kind::Texts,
                Absent::Unnamed,
                "The names of the two bands, by default the first two.",
            ),
        ],
        normalized_difference,
    ),
    (
        "Image.reduceRegion",
        "Dictionary<Object>",
        "Reduces the pixels of each band in a rectangle, in the pixel grid of the image.",
        &[
            required("image", Kind::Image, "The image."),
            required("reducer", Kind::Reducer, "The reducer."),
            optional(
                "geometry",
                Kind::Geometry,
                Absent::Unnamed,
                "The rectangle, by default the whole image.",
            ),
            optional(
                "scale",
                Kind::Float,
                Absent::Unnamed,
                "The scale in metres. It must be that of the image.",
            ),
            optional(
                "crs",
                Kind::Projection,
                Absent::Unnamed,
                "The reference system. It must be that of the image.",
            ),
            optional(
                "crsTransform",
                Kind::Floats,
                Absent::Unnamed,
                "The transform of the pixel grid. It must lie on the pixels of the image.",
            ),
            fixed(
                "bestEffort",
                Kind::Boolean,
                Absent::Flag(false),
                "Whether to use a larger scale for too many pixels, which the simulator does not.",
            ),
            optional(
                "maxPixels",
                Kind::Long,
                Absent::Number(1e7),
                "The most pixels to reduce.",
            ),
            fixed(
                "tileScale",
                Kind::Float,
                Absent::Number(1.0),
                "The size of tiles, which the simulator does not have.",
            ),
        ],
        reduce_region,
    ),
    (
        "GeometryConstructors.Rectangle",
        "Geometry",
        "Makes a rectangle from its low and high corners.",
        &[
            required("coordinates", Kind::Objects, "The corners."),
            SYSTEM,
            GEODESIC,
            EVEN_ODD,
        ],
        rectangle,
    ),
    (
        "GeometryConstructors.Polygon",
        "Geometry",
        "Makes a polygon, which must be a rectangle along the axes.",
        &[
            required("coordinates", Kind::Objects, "One ring."),
            SYSTEM,
            GEODESIC,
            fixed(
                "maxError",
                Kind::ErrorMargin,
                Absent::Unnamed,
                "Not supported: nothing is reprojected.",
            ),
            EVEN_ODD,
        ],
        polygon,
    ),
    (
        "GeometryConstructors.BBox",
        "Geometry",
        "Makes a rectangle in EPSG:4326 with straight edges.",
        &[
            required("west", Kind::Float, "The western longitude."),
            required("south", Kind::Float, "The southern latitude."),
            required("east", Kind::Float, "The eastern longitude."),
            required("north", Kind::Float, "The northern latitude."),
        ],
        |_, a| {
            let [Some(west), Some(south), Some(east), Some(north)] =
                ["west", "south", "east", "north"].map(|name| a.number(name))
            else {
                return Err(unchecked());
            };
            region(
                "GeometryConstructors.BBox",
                None,
                [west, south, east, north],
            )
        },
    ),
    (
        "Projection",
        "Projection",
        "Names a reference system.",
        &[
            required("crs", Kind::Object, "Its EPSG code."),
            fixed(
                "transform",
                Kind::Objects,
                Absent::Unnamed,
                "Not supported.",
            ),
            fixed(
                "transformWkt",
                Kind::Text,
                Absent::Unnamed,
                "Not supported.",
            ),
        ],
        |_, a| {
            let code = a.get("crs").and_then(Value::text).unwrap_or_default();
            if metres_per_unit(code).is_none() {
                return Err(wrong(format!(
                    "Projection: The simulator knows the systems {KNOWN_SYSTEMS}."
                )));
            }
            Ok(Value::Projection(code.into()))
        },
    ),
];

static ALGORITHMS: LazyLock<Vec<Algorithm>> = LazyLock::new(|| {
    let mut out: Vec<Algorithm> = FUNCTIONS
        .into_iter()
        .map(|(name, returns, description, arguments, run)| Algorithm {
            name: name.into(),
            returns,
            description: description.into(),
            arguments: arguments.to_vec(),
            run: Run::Function(run),
        })
        .collect();
    for operator in Operator::ALL {
        let name = operator.name();
        let zero = if operator == Operator::Divide {
            " Division by 0 gives 0."
        } else {
            ""
        };
        let does = format!("Computes {name} of two values.{zero}");
        out.push(Algorithm {
            name: format!("Number.{name}"),
            returns: "Number",
            description: does.clone(),
            arguments: vec![
                required("left", Kind::Number, "The left value."),
                required("right", Kind::Number, "The right value."),
            ],
            run: Run::Numbers(operator),
        });
        out.push(Algorithm {
            name: format!("Image.{name}"),
            returns: "Image<unknown bands>",
            description: format!(
                "{does} The bands are matched by name, else in their order. An image of one band is used for every band of the other."
            ),
            arguments: vec![
                required("image1", Kind::Image, "The left image."),
                required("image2", Kind::Image, "The right image."),
            ],
            run: Run::Images(operator),
        });
    }
    let inputs = fixed(
        "numInputs",
        Kind::Integer,
        Absent::Number(1.0),
        "The number of inputs. The simulator has only 1.",
    );
    for reducer in Reducer::ALL {
        let name = reducer.name();
        out.push(Algorithm {
            name: format!("Reducer.{name}"),
            returns: "Reducer",
            description: format!("Returns the reducer {name}. It has one input."),
            arguments: match reducer {
                Reducer::Min | Reducer::Max => vec![inputs],
                _ => vec![],
            },
            run: Run::Reducer(reducer),
        });
    }
    out
});

pub fn find(name: &str) -> Result<&'static Algorithm> {
    ALGORITHMS
        .iter()
        .find(|algorithm| algorithm.name == name)
        .ok_or_else(|| {
            let names: Vec<&str> = ALGORITHMS.iter().map(|a| a.name.as_str()).collect();
            unserved(format!(
                "The simulator does not implement the algorithm {}. It has {}.",
                quote(name),
                names.join(", ")
            ))
        })
}

pub fn list() -> Json {
    let arguments = |argument: &Argument| {
        let mut out = json!({
            "argumentName": argument.name, "type": argument.kind.name(),
            "description": argument.description,
        });
        let value: Json = match argument.absent {
            Absent::Refused => return out,
            Absent::Unnamed => Json::Null,
            Absent::Flag(flag) => flag.into(),
            Absent::Number(number) => number.into(),
        };
        out["optional"] = true.into();
        if !value.is_null() {
            out["defaultValue"] = value;
        }
        out
    };
    let algorithm = |algorithm: &Algorithm| {
        json!({
            "name": format!("algorithms/{}", algorithm.name),
            "description": algorithm.description,
            "arguments": algorithm.arguments.iter().map(arguments).collect::<Vec<_>>(),
            "returnType": algorithm.returns,
        })
    };
    json!({"algorithms": ALGORITHMS.iter().map(algorithm).collect::<Vec<_>>()})
}

impl Algorithm {
    pub fn invoke(
        &self,
        c: &mut Computation<'_>,
        given: &BTreeMap<String, Value>,
    ) -> Result<Value> {
        let name = &self.name;
        for key in given.keys() {
            if !self.arguments.iter().any(|known| known.name == key) {
                return Err(wrong(format!("{name} has no argument {}.", quote(key))));
            }
        }
        for argument in &self.arguments {
            let value = given
                .get(argument.name)
                .filter(|value| !matches!(value, Value::Null));
            let Some(value) = value else {
                if matches!(argument.absent, Absent::Refused) {
                    return Err(wrong(format!(
                        "{name}: Parameter '{}' is required and may not be null.",
                        argument.name
                    )));
                }
                continue;
            };
            if argument.fixed {
                if !argument.absent.is(value) {
                    return Err(unserved(format!(
                        "The simulator does not support this value of the argument {} of {name}.",
                        argument.name
                    )));
                }
            } else if !argument.kind.accepts(value) {
                return Err(wrong(format!(
                    "{name}, argument '{}': Invalid type. Expected type: {}.",
                    argument.name,
                    argument.kind.name()
                )));
            }
        }
        let given = Arguments(given);
        match self.run {
            Run::Function(run) => run(c, given),
            Run::Numbers(operator) => {
                let (left, right) = given
                    .number("left")
                    .zip(given.number("right"))
                    .ok_or_else(unchecked)?;
                let value = operator.of(left, right);
                if value.is_infinite() {
                    return Err(wrong(format!(
                        "{name}: The result is too large for a double."
                    )));
                }
                Ok(Value::Number(value))
            }
            Run::Images(operator) => {
                let (a, b) = (given.image("image1")?, given.image("image2")?);
                let bands = image::operate(&mut c.budget, operator, a, b)?;
                Ok(Value::Image(Rc::new(bands)))
            }
            Run::Reducer(reducer) => Ok(Value::Reducer(reducer)),
        }
    }
}

fn load(c: &mut Computation<'_>, a: Arguments<'_>) -> Result<Value> {
    let id = a.get("id").and_then(Value::text).ok_or_else(unchecked)?;
    let found = match id.strip_prefix(asset_name("").as_str()) {
        None => None,
        Some(path) => match c.image(path) {
            Err(Fault::Refused(refusal)) if refusal.code == 404 => None,
            bands => Some(bands?),
        },
    };
    found.map(Value::Image).ok_or_else(|| {
        wrong(format!(
            "Image.load: Image asset '{}' not found (does not exist or caller does not have access). The simulator has the images of its project and no public catalogue.",
            clip(id)
        ))
    })
}

fn constant(c: &mut Computation<'_>, a: Arguments<'_>) -> Result<Value> {
    let value = a.get("value").ok_or_else(unchecked)?;
    let bands = if let Some(value) = value.number() {
        vec![Band::constant("constant".into(), value)]
    } else {
        let numbers: Option<Vec<f64>> = value
            .list()
            .and_then(|list| list.iter().map(Value::number).collect());
        let numbers = numbers.ok_or_else(|| {
            wrong("Image.constant: The value must be a number or a list of numbers. The simulator has no arrays.")
        })?;
        if numbers.is_empty() || numbers.len() > MOST_COMPUTED {
            return Err(wrong(format!(
                "Image.constant: An image has 1 to {MOST_COMPUTED} bands."
            )));
        }
        let band = |(i, value)| Band::constant(format!("constant_{i}"), value);
        numbers.into_iter().enumerate().map(band).collect()
    };
    c.budget.spend(bands.len() as i64 * BAND_COST)?;
    Ok(Value::Image(Rc::new(bands)))
}

fn normalized_difference(c: &mut Computation<'_>, a: Arguments<'_>) -> Result<Value> {
    const FUNCTION: &str = "Image.normalizedDifference";
    let mut bands = a.image("input")?;
    let chosen;
    if let Some(names) = a.list("bandNames") {
        if names.len() != 2 {
            return Err(wrong(format!("{FUNCTION}: bandNames must have two names.")));
        }
        chosen = select(&mut c.budget, FUNCTION, bands, names, None, false)?;
        bands = &chosen;
    }
    let [first, second, ..] = bands else {
        return Err(wrong(format!("{FUNCTION}: The image needs two bands.")));
    };
    let band = image::normalized_difference(&mut c.budget, first, second)?;
    Ok(Value::Image(Rc::new(vec![band])))
}

/// Compares lengths that clients compute.
pub fn near(a: f64, b: f64) -> bool {
    (a - b).abs() <= 1e-9 * b.abs()
}

/// Whether an offset that a client computes is one in whole pixels.
pub fn whole(n: f64) -> bool {
    n.abs() < 2_147_483_648.0 && (n - n.round()).abs() < 1e-6
}

fn reduce_region(c: &mut Computation<'_>, a: Arguments<'_>) -> Result<Value> {
    const FUNCTION: &str = "Image.reduceRegion: ";
    let bands = a.image("image")?;
    let Some(grid) = bands.first().and_then(|band| band.grid.as_deref()) else {
        return Err(wrong(format!(
            "{FUNCTION}An image of constants has no pixel grid to reduce in."
        )));
    };
    let metres = metres_per_unit(&grid.crs).unwrap_or(1.0);
    let (wide, high) = (metres * grid.scale_x, -metres * grid.scale_y);
    let (scale, transform) = (a.number("scale"), a.list("crsTransform"));
    let placed = scale.is_some() || transform.is_some();
    let on_grid = |transform: &[Value]| {
        let numbers: Vec<f64> = transform.iter().filter_map(Value::number).collect();
        let [x, 0.0, east, 0.0, y, north] = numbers[..] else {
            return false;
        };
        near(x, grid.scale_x)
            && near(y, grid.scale_y)
            && whole((east - grid.translate_x) / grid.scale_x)
            && whole((north - grid.translate_y) / grid.scale_y)
    };
    let fits = !(scale.is_some() && transform.is_some())
        && a.projection("crs")
            .is_none_or(|crs| **crs == *grid.crs && placed)
        && scale.is_none_or(|scale| near(scale, wide) && near(scale, high))
        && transform.is_none_or(on_grid);
    if !fits {
        return Err(wrong(format!(
            "{FUNCTION}The simulator reduces only in the pixels of the image, {grid}, which are {wide} by {high} metres. Leave scale, crs and crsTransform out, or give a crs with one of the other two."
        )));
    }
    let mut window = Window {
        left: 0.0,
        top: 0.0,
        right: grid.width as f64,
        bottom: grid.height as f64,
    };
    if let Some(Value::Region(region)) = a.get("geometry") {
        if *region.crs != *grid.crs {
            return Err(wrong(format!(
                "{FUNCTION}The geometry is in {} and the image in {}. The simulator does not reproject.",
                region.crs, grid.crs
            )));
        }
        let column = |x: f64| (x - grid.translate_x) / grid.scale_x;
        let row = |y: f64| (y - grid.translate_y) / grid.scale_y;
        window = Window {
            left: column(region.west),
            top: row(region.north),
            right: column(region.east),
            bottom: row(region.south),
        };
    }
    let most = a.number("maxPixels").unwrap_or(1e7);
    let found =
        (window.right.ceil() - window.left.floor()) * (window.bottom.ceil() - window.top.floor());
    if found > most || found.is_nan() {
        let found = if found.is_infinite() {
            "+Inf".into()
        } else {
            format!("{found:.0}")
        };
        return Err(wrong(format!(
            "{FUNCTION}Too many pixels in the region. Found {found}, but maxPixels allows only {most:.0}."
        )));
    }
    let Some(Value::Reducer(reducer)) = a.get("reducer") else {
        return Err(unchecked());
    };
    let mut out = BTreeMap::new();
    for band in bands {
        let value = image::reduce(&mut c.budget, *reducer, band, window)?;
        out.insert(band.id.clone(), value.map_or(Value::Null, Value::Number));
    }
    Ok(Value::Map(Rc::new(out)))
}

/// Lets an edge that a client computes from a pixel grid miss the end of the
/// world by the rounding of doubles, in degrees.
const SLACK: f64 = 1e-9;

fn planar(function: &str, a: Arguments<'_>, edges: [f64; 4]) -> Result<Value> {
    if !matches!(a.get("geodesic"), Some(Value::Flag(false))) {
        return Err(wrong(format!(
            "{function}: The simulator has only straight edges. Set geodesic to false; Earth Engine curves the edges when it is left out."
        )));
    }
    region(function, a.projection("crs"), edges)
}

fn region(function: &str, crs: Option<&Rc<str>>, edges: [f64; 4]) -> Result<Value> {
    let [west, south, east, north] = edges;
    let crs = crs.cloned().unwrap_or_else(|| "EPSG:4326".into());
    let beyond = west < -180.0 - SLACK
        || east > 180.0 + SLACK
        || south < -90.0 - SLACK
        || north > 90.0 + SLACK;
    if west >= east || south >= north || *crs == *"EPSG:4326" && beyond {
        return Err(wrong(format!(
            "{function}: The rectangle must have its low corner first and lie between -180 and 180 degrees of longitude and -90 and 90 of latitude."
        )));
    }
    Ok(Value::Region(Rc::new(Region {
        crs,
        west,
        south,
        east,
        north,
    })))
}

/// Up to five pairs of numbers.
fn points(list: &[Value]) -> Option<Vec<[f64; 2]>> {
    let pair = |value: &Value| match value.list()? {
        [x, y] => Some([x.number()?, y.number()?]),
        _ => None,
    };
    list.iter()
        .map(pair)
        .collect::<Option<Vec<_>>>()
        .filter(|points| points.len() <= 5)
}

fn rectangle(_: &mut Computation<'_>, a: Arguments<'_>) -> Result<Value> {
    const FUNCTION: &str = "GeometryConstructors.Rectangle";
    let list = a.list("coordinates").ok_or_else(unchecked)?;
    let flat: Option<Vec<f64>> = list.iter().map(Value::number).collect();
    let edges = match (flat.as_deref(), points(list).as_deref()) {
        (Some([west, south, east, north]), _) => [*west, *south, *east, *north],
        (_, Some([[west, south], [east, north]])) => [*west, *south, *east, *north],
        _ => {
            return Err(wrong(format!(
                "{FUNCTION}: coordinates must be the low and the high corner as pairs of numbers."
            )));
        }
    };
    planar(FUNCTION, a, edges)
}

/// The low and the high corner of a ring along the axes.
fn corners(ring: &[[f64; 2]]) -> Option<[f64; 4]> {
    let ring = match ring {
        [rest @ .., last] if rest.len() == 4 && *last == rest[0] => rest,
        ring => ring,
    };
    let &[a, b, c, d] = ring else {
        return None;
    };
    // The axis along which the first edge runs.
    let first = usize::from(a[0] == b[0]);
    let along = [(a, b), (b, c), (c, d), (d, a)]
        .iter()
        .enumerate()
        .all(|(i, (from, to))| {
            let across = 1 - (first + i) % 2;
            from[across] == to[across]
        });
    along.then(|| {
        [
            a[0].min(c[0]),
            a[1].min(c[1]),
            a[0].max(c[0]),
            a[1].max(c[1]),
        ]
    })
}

fn polygon(_: &mut Computation<'_>, a: Arguments<'_>) -> Result<Value> {
    const FUNCTION: &str = "GeometryConstructors.Polygon";
    let mut list = a.list("coordinates").ok_or_else(unchecked)?;
    if let [ring] = list {
        list = ring.list().unwrap_or_default();
    }
    let edges = points(list).and_then(|ring| corners(&ring)).ok_or_else(|| {
        wrong(format!(
            "{FUNCTION}: The simulator has only polygons of one ring that are rectangles along the axes."
        ))
    })?;
    planar(FUNCTION, a, edges)
}
