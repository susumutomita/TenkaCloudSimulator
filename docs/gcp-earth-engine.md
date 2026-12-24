# Google Cloud Earth Engine

Issue [#398](https://github.com/susumutomita/TenkaCloudSimulator/issues/398). A team imports its own GeoTIFF from the simulated Cloud Storage as an image asset. The simulator then evaluates expressions over the stored pixels, for real: band arithmetic, a normalized difference, and statistics of a rectangle. There is no public data catalog, no map and no sample imagery. An image that the team did not import does not exist.

The endpoint is `/_simulator/providers/gcp/earthengine/v1/`. The names follow the discovery document that Google publishes at `https://earthengine.googleapis.com/$discovery/rest?version=v1`, revision 20261215, and the [REST reference](https://developers.google.com/earth-engine/reference/rest). `google-api-python-client` 2.199.0 does not contain that document. The algorithms follow the [function reference](https://developers.google.com/earth-engine/apidocs).

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`projects.assets.create`](https://developers.google.com/earth-engine/reference/rest/v1/projects.assets/create), only a folder | `earthengine.assets.create` |
| [`projects.assets.get`](https://developers.google.com/earth-engine/reference/rest/v1/projects.assets/get) | `earthengine.assets.get` |
| [`projects.listAssets`](https://developers.google.com/earth-engine/reference/rest/v1/projects/listAssets) and [`projects.assets.listAssets`](https://developers.google.com/earth-engine/reference/rest/v1/projects.assets/listAssets) | `earthengine.assets.list` |
| [`projects.assets.patch`](https://developers.google.com/earth-engine/reference/rest/v1/projects.assets/patch) | `earthengine.assets.update` |
| [`projects.assets.delete`](https://developers.google.com/earth-engine/reference/rest/v1/projects.assets/delete) | `earthengine.assets.delete` |
| [`projects.assets.getPixels`](https://developers.google.com/earth-engine/reference/rest/v1/projects.assets/getPixels) | `earthengine.assets.get` |
| [`projects.image.import`](https://developers.google.com/earth-engine/reference/rest/v1/projects.image/import) | `earthengine.imports.create` |
| [`projects.image.computePixels`](https://developers.google.com/earth-engine/reference/rest/v1/projects.image/computePixels), [`projects.value.compute`](https://developers.google.com/earth-engine/reference/rest/v1/projects.value/compute) and [`projects.algorithms.list`](https://developers.google.com/earth-engine/reference/rest/v1/projects.algorithms/list) | `earthengine.computations.create` |
| [`projects.operations.get`](https://developers.google.com/earth-engine/reference/rest/v1/projects.operations/get) | `earthengine.operations.get` |
| [`projects.operations.list`](https://developers.google.com/earth-engine/reference/rest/v1/projects.operations/list) | `earthengine.operations.list` |

The permissions are those of the [permission reference](https://docs.cloud.google.com/iam/docs/roles-permissions/earthengine). The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity, and any other project in the path, receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the asset.

### The official Python client

The simulator also serves `GET /_simulator/providers/gcp/earthengine/$discovery/rest`, a description of the methods above that it writes itself. The official client `earthengine-api` reads it when it starts, and then takes its functions from `algorithms.list`. Every request needs the token of the simulator in the header `X-Simulator-Token`, for example through an `http_transport` that adds it:

```python
import ee, google.auth.credentials, httplib2

class Local(httplib2.Http):
    def request(self, uri, method="GET", body=None, headers=None, **more):
        return super().request(uri, method, body, {**(headers or {}), "X-Simulator-Token": TOKEN}, **more)

ee.Initialize(google.auth.credentials.AnonymousCredentials(), project="PROJECT", http_transport=Local(),
              url="http://127.0.0.1:PORT/_simulator/providers/gcp/earthengine")
```

A function of the client that needs an algorithm outside the list below stops in the client.

`test/e2e/gcp_earth_engine_sdk.py` runs version 1.7.57 of this client against the binary: an import, a restart, statistics and pixels compared with the file, two refusals and the cleanup. It is not part of `make e2e` or CI, because this client asks for a newer `google-api-python-client` than the pinned one. The [check with a browser and two teams](gcp-console.md#check-eleven-services-in-two-teams) uses the pinned client with the description above.

## Assets

- The root folder always exists. Its name is `projects/PROJECT/assets/`, with the slash: the discovery document has no method for the path without it, and the simulator returns `501` there. `assets.get` returns the quota with it. `projects/PROJECT:listAssets` lists it as well. Another asset needs its folder first.
- A part of a name has 1 to 100 letters, digits, hyphens and underscores.
- A list of a folder has the `BASIC` view: type, name and ID. The reference says so and ignores `view` and `filter` for folders.
- `assets.patch` changes `startTime`, `endTime` and `properties`. `updateMask` is a text or, as the official client sends it, an object with `paths`. `properties.NAME` changes one property, and deletes it if the asset of the request does not have it. Without a mask all three are replaced.
- A folder must be empty before it is deleted. The reply is `400 FAILED_PRECONDITION` otherwise.

## Import an image

Upload the file with the [Cloud Storage API](gcp-storage.md) of the simulator first. `POST projects/PROJECT/image:import` then takes:

```json
{"imageManifest": {"name": "projects/PROJECT/assets/field",
  "tilesets": [{"id": "t", "sources": [{"uris": ["gs://scenes/field.tif"]}]}],
  "bands": [{"id": "NIR", "tilesetId": "t", "tilesetBandIndex": 0}, {"id": "RED", "tilesetId": "t", "tilesetBandIndex": 1}]}}
```

The import runs within the request, so its operation is already done. `metadata.stages` says which bytes were read and what they held. If the object does not exist or cannot be read, the state is `FAILED`, `error` has the reason and nothing is stored. A request that cannot be met, for example with a name that is taken, makes no operation.

- The manifest has one tileset with one source and one URI. `missingData` of the manifest or of a band, `properties`, `startTime` and `endTime` are read. Any other member is refused with its path, `pyramidingPolicy` among them: the simulator keeps no pyramid.
- Without `bands`, every band is imported as `b1`, `b2` and so on.
- `overwrite` replaces an image. A `requestId` that an operation already has returns `409 ALREADY_EXISTS`.

### The GeoTIFF subset

A file is read only if the simulator knows everything that it says about its pixels:

- Classic TIFF in either byte order with one image, in strips, without compression or predictor, stored from the top left. The bands lie interleaved or one after another.
- Samples of `UINT8`, `INT8`, `UINT16`, `INT16`, `UINT32`, `INT32`, `FLOAT` or `DOUBLE`, the same in all bands, and no alpha band.
- A place given by `ModelPixelScale` and one `ModelTiepoint`, with `PixelIsArea`, in `EPSG:4326`, `EPSG:3857` or a UTM zone on WGS 84 (`EPSG:32601` to `32660` and `32701` to `32760`).
- `GDAL_NODATA` masks its value. A pixel that is infinite, or not a number without being marked as missing, fails the import.

`gdal_translate -of GTiff -co COMPRESS=NONE -co TILED=NO IN.tif OUT.tif` writes this form.

## Expressions

An [`Expression`](https://developers.google.com/earth-engine/reference/rest/v1/Expression) can hold `constantValue`, `integerValue`, `arrayValue`, `dictionaryValue`, `valueReference` and `functionInvocationValue` with a `functionName`. A referenced value is computed once. `functionDefinitionValue`, `argumentReference`, `functionReference` and `bytesValue` are refused.

| Algorithm | Notes |
| --- | --- |
| `Number.add`, `subtract`, `multiply`, `divide` | Division by 0 gives 0, as the reference says |
| `Image.load` | An image of the project, in its latest version |
| `Image.constant` | A number gives the band `constant`, a list `constant_0`, `constant_1` and so on |
| `Image.select` | By name, by index, or by an RE2 expression that matches the whole name. A band cannot be selected twice |
| `Image.normalizedDifference` | The band `nd`. A negative input masks the pixel |
| `Image.add`, `subtract`, `multiply`, `divide` | Bands are matched as the [reference](https://developers.google.com/earth-engine/apidocs/ee-image-add) says. A pixel that is masked in one image is masked in the result |
| `Image.reduceRegion` | See below |
| `Reducer.mean`, `sum`, `min`, `max`, `count` | One input |
| `GeometryConstructors.Rectangle`, `Polygon`, `BBox` | Only rectangles along the axes, with `geodesic` set to `false` |
| `Projection` | The code of a system above |

Any other algorithm returns `501 UNIMPLEMENTED` with its name.

`value:compute` returns a number, text, list or dictionary. `image:computePixels` and `assets.getPixels` return the pixels of an image as `NPY`, a structured NumPy array with a field for each band. A masked pixel is 0 there. The other formats are refused, also the default, which is a PNG picture. `grid` selects a part of the pixels and must lie on them.

### Statistics of a region

[`Image.reduceRegion`](https://developers.google.com/earth-engine/guides/reducers_reduce_region) works in the pixels of the image. A `scale`, `crs` or `crsTransform` that asks for other pixels is refused, and so is a geometry in another system: the simulator does not reproject or resample.

- `mean` and `sum` weight a pixel by the part of it that lies in the region, in 8 bits as the guide says: below 1/256 the weight is 0.
- `count`, `min` and `max` take the pixels whose center lies in the region.
- Masked pixels do not count. Without a valid pixel the result is `null`, and 0 for `count`.
- More pixels than `maxPixels`, 10,000,000 by default, is an error.

### Rules of the simulator

The reference leaves these open, or the simulator is narrower:

- `min` and `max` are treated as unweighted. The guide names only `count` as an example.
- The normalized difference of two zeros is masked.
- An integer result has the range that its inputs allow. The quotient of two integers is a `FLOAT`. The reference says only that the type is the union of the input types.
- A result that is too large for its type is an error.
- A rectangle in `EPSG:4326` lies between -180 and 180 and between -90 and 90 degrees. An edge that misses these ends by at most 1e-9 degrees, the rounding of a computed edge, is accepted. An image can reach past them by part of a pixel; without a `geometry` its whole area is reduced.
- The size of a pixel in degrees is taken at the equator, 111,319.49 metres for a degree.

## Limits

Earth Engine has [250 GB and 10,000 assets](https://developers.google.com/earth-engine/guides/usage) as its default quota. The simulator has its own:

| Item | Limit |
| --- | --- |
| Assets of the project | 1,000, and 32 MiB with their metadata. Beyond it the reply is `429 RESOURCE_EXHAUSTED` |
| Source file and pixels of an image | 1 MiB, the largest object of the [simulated Cloud Storage](gcp-storage.md), 8,192 pixels on a side, 32 bands |
| Properties of an asset | 100, and 64 KiB with the rest of its metadata |
| Stored operations | The newest 100 of the project |
| Expression | 256 KiB and 200 levels. A function takes one, or two through a `valueReference` |
| Expression for band names | 200 bytes, and 2,000 instructions when compiled |
| One computation | 10 seconds, 64 MiB of pixels, 100 bands of an image. One runs at a time |
| Pixels of a reply | 4 MiB |
| Value of a reply | 1 MiB |

A computation reads its images in short transactions and works outside of them. It stops when the client goes away.

## What is refused

These methods return `501 UNIMPLEMENTED`:

| Methods | Why |
| --- | --- |
| `maps`, `thumbnails`, `filmstripThumbnails`, `videoThumbnails`, `featureView`, `featureViews` | The simulator renders no pictures or tiles |
| `image.export`, `table.export`, `video.export`, `videoMap.export`, `map.export`, `classifier.export` | It does not export |
| `table.import`, `table.computeFeatures`, `tables`, `assets.listFeatures`, `imageCollection.computeImages` | It has no tables or collections, and `assets.create` makes none |
| `image.importExternal` | An image keeps its own copy of the pixels |
| `assets.copy`, `assets.move`, `assets.getIamPolicy`, `assets.setIamPolicy`, `assets.testIamPermissions`, `getConfig`, `updateConfig`, `locations` | Not part of this subset |
| `operations.cancel`, `operations.delete`, `operations.wait` | No operation is ever active |

A member that the simulator does not read returns `400 INVALID_ARGUMENT` with its path.

## Console

Select **Google Cloud → Earth Engine** as the project owner. The page lists the assets of a folder, creates folders, imports a GeoTIFF object, and shows the bands of an image. **Values of a region** shows up to 16 by 16 pixels of a band, or of the normalized difference of two bands, with their mean, minimum, maximum, sum and count. The [API reference](/_simulator/docs/gcp-earth-engine.html) can send the same requests.
