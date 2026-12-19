# Amazon Location Service

The simulator serves Amazon Location Service through the pinned botocore 1.41.6 `location` model (protocol rest-json, SigV4 service `geo`). Maps, place indexes and route calculators are configuration metadata. Geofence collections, geofences, trackers, device positions, tracker consumers and geofence evaluation are stored and evaluated natively in each team's SQLite database. Nothing contacts AWS, Esri, HERE, Grab or Open Data, and no map data is bundled.

Sources read for this page (2026-12-11): the operation documentation strings of the pinned botocore model; the service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/geo/geo.json`; the developer guide pages "Amazon Location Service quotas" (`location/previous/developerguide/location-quotas.html`, which opens with the note that a new version of the Places, Maps and Routes APIs was released) and "React to Amazon Location Service events with Amazon EventBridge" (`location/latest/developerguide/location-events.html`). The new standalone Maps, Places and Routes APIs are separate botocore models (`geo-maps`, `geo-places`, `geo-routes`) and are not served. No end-of-support date for the resources served here was found on those pages.

SDK clients must turn off host-prefix injection (botocore `inject_host_prefix=False`): the official `cp.maps.`, `cp.places.`, `cp.routes.`, `cp.tracking.`, `cp.geofencing.`, `cp.metadata.`, `tracking.` and `geofencing.` host prefixes cannot address the loopback endpoint.

## Operations

| Operation | IAM action checked | Behaviour |
| --- | --- | --- |
| `CreateMap`, `DescribeMap`, `ListMaps`, `UpdateMap`, `DeleteMap` and the same five for place indexes, route calculators, trackers and geofence collections | `geo:<Operation>`; a create that carries `Tags` also `geo:TagResource` on the new ARN | Generic catalog resources. Quotas from the quotas page: 40 maps, 40 place indexes, 40 route calculators, 500 trackers and 1,500 geofence collections per Region (`ServiceQuotaExceededException`, HTTP 402). Map styles must name the Esri, HERE, Grab or Open Data provider; place indexes and route calculators accept `Esri`, `Grab` and `Here`. `PricingPlan` is accepted only as `RequestBasedUsage`. `UpdateMap` refuses `ConfigurationUpdate`. KMS keys are stored without checks. `DescribeGeofenceCollection` reports `GeofenceCount`, counted in the same read transaction. |
| `PutGeofence`, `BatchPutGeofence`, `GetGeofence`, `ListGeofences`, `BatchDeleteGeofence` | `geo:<Operation>` on the collection ARN | Geofences below. |
| `BatchEvaluateGeofences` | `geo:BatchEvaluateGeofences` on the collection ARN | Evaluation below. |
| `BatchUpdateDevicePosition`, `GetDevicePosition`, `BatchGetDevicePosition`, `GetDevicePositionHistory`, `ListDevicePositions`, `BatchDeleteDevicePositionHistory` | `geo:<Operation>` on the tracker ARN | Device positions below. |
| `AssociateTrackerConsumer`, `DisassociateTrackerConsumer`, `ListTrackerConsumers` | `geo:<Operation>` on the tracker ARN | Tracker consumers below. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | `geo:<Operation>` | Any stored Location resource. |

Every other operation of the model answers HTTP 501 `UnknownOperationException`: `GetMapTile`, `GetMapStyleDescriptor`, `GetMapGlyphs`, `GetMapSprites`, `SearchPlaceIndexForText`, `SearchPlaceIndexForPosition`, `SearchPlaceIndexForSuggestions`, `GetPlace`, `CalculateRoute` and `CalculateRouteMatrix` would need map, place or road data that the simulator does not have and will not invent; `ForecastGeofenceEvents`, `VerifyDevicePosition` and the API key operations (`CreateKey`, `DescribeKey`, `ListKeys`, `UpdateKey`, `DeleteKey`) are not implemented.

Each operation checks exactly the action the service authorization reference lists for it, on the collection or tracker ARN built from the name in the path, before any row is read: a denied caller cannot tell whether the resource exists, and a denied or refused call changes nothing. `AccessDeniedException` answers HTTP 403, as the model states.

## Geofences

A geofence holds exactly one of `Polygon`, `Circle` and `MultiPolygon`; `GetGeofence` and `ListGeofences` return it in the format it was stored in, with `Status` `ACTIVE` (storage is synchronous). The documented rules are enforced with `ValidationException` (`PutGeofence`) or a `ValidationError` entry (`BatchPutGeofence`, which stores the other entries):

- every linear ring has 4 or more vertices and ends with its first vertex; no vertex repeats the one before it;
- the exterior ring is counter-clockwise and every interior ring clockwise (signed planar area);
- no ring intersects itself and no two rings touch or cross; every interior ring lies inside the exterior ring and no interior ring contains another;
- a `Polygon` or a whole `MultiPolygon` has at most 1,000 vertices; each edge of a `MultiPolygon` component intersects at most 5 edges of the other components and at most 100,000 edges intersect in all (shared collinear edges are not counted);
- a `Circle` radius is greater than 0 and at most 100,000 m;
- every position is WGS 84 with longitude in -180..180 and latitude in -90..90.

`Geobuf` is refused with `ValidationException` because the simulator does not decode it. `ListGeofences` is ordered by `GeofenceId`, takes `MaxResults` 1-100 (default 100) and returns a `NextToken` bound to the collection and operation; a foreign token answers `ValidationException`. `BatchDeleteGeofence` reports a missing ID as a `ResourceNotFoundError` entry. The documented quota of 50,000 geofences per collection answers `ValidationException` (the API reference names no other error for it); a replacement of an existing ID is always allowed. The simulator also keeps at most 16 MiB of stored geofence geometry and properties per team (`ValidationException`); this budget is the simulator's own.

## Evaluation and events

Containment is the simulator's own rule; AWS does not document its algorithm. A polygon holds a position on or inside its exterior ring and not strictly inside a hole, tested in the plane of longitude and latitude degrees; a `MultiPolygon` holds it when any component does. A circle holds a position whose haversine great-circle distance on a sphere of 6,371,008.8 m is at most the radius. Geofences crossing the antimeridian are not treated specially.

`BatchEvaluateGeofences`, and `BatchUpdateDevicePosition` for every collection linked to the tracker, compare the geofences that hold a position with the geofences the device was last observed within. As the operation documentation states, that membership is kept for 30 days after the device's most recent update; it is evaluated on read against the engine clock, with no background work. The evaluation records an `EXIT` for each still existing geofence the device left and then an `ENTER` for each geofence it entered. A geofence deleted while a device was inside is forgotten without an event. `Accuracy` is not used for evaluation, as documented. A device ID needs no tracker. A position outside the WGS 84 range is reported as a `ValidationError` entry with its `DeviceId` and `SampleTime` and changes nothing.

AWS publishes these events to the EventBridge default event bus. The simulator's EventBridge routes only custom event buses, so the events are not published; they are kept in the documented EventBridge event shape (`detail-type` `Location Geofence Event`, `source` `aws.geo`, `resources` the collection ARN and, for tracker updates, the tracker ARN, and `detail` with `EventType`, `GeofenceId`, `DeviceId`, `SampleTime`, `Position` and, when present, `Accuracy`, `GeofenceProperties` and `PositionProperties`). A tracker with `EventBridgeEnabled` also records a `Location Device Position Event` (`EventType` `UPDATE`) for every stored position. The last 1,000 events per Region are kept; `GET /_simulator/v1/location/{region}/events` lists the newest 100, newest first, for the team operator only (403 for participants), and the console shows them. Both bounds are the simulator's own.

The simulator tracks the membership of at most 10,000 devices per collection within the 30-day window (its own bound); an evaluation for a further device is a `ValidationError` entry.

## Device positions

Positions are retained for 30 days after receipt (documented), evaluated on read against the engine clock and pruned by the next write to the same tracker. `PositionFiltering` follows the `CreateTracker` documentation, measured from the device's latest retained position by `SampleTime`:

- `TimeBased` (default): every update is evaluated against linked collections; a position is stored only when no retained position of the device has a `SampleTime` within 30 seconds of it, so at most one position per 30 seconds is kept.
- `DistanceBased`: a move under 30 m (haversine) is neither stored nor evaluated.
- `AccuracyBased`: a move under the sum of both horizontal accuracies (default 0 when an update has no `Accuracy`) is neither stored nor evaluated.

`GetDevicePosition` returns the retained position with the latest `SampleTime` and answers `ResourceNotFoundException` (404) when there is none. `BatchGetDevicePosition` reports a device without a position as a `ResourceNotFoundError` entry. `GetDevicePositionHistory` uses the documented default window (the 24 hours before the request, end exclusive), refuses a start that is not before the end with `ValidationException`, is ordered by `SampleTime` and pages with `MaxResults` 1-100 (default 100) and a `NextToken` bound to the tracker and device. `ListDevicePositions` lists each device's latest retained position ordered by `DeviceId`, without `ReceivedTime`, optionally filtered by a `FilterGeometry` polygon of closed rings with 4 to 1,000 vertices in all; the model declares no `ResourceNotFoundException` for it, so a missing tracker answers `ValidationException`. `BatchDeleteDevicePositionHistory` deletes the named devices' positions and reports no error for a device without positions. Timestamps are kept to the millisecond, so a returned `SampleTime` selects itself as a `StartTimeInclusive`.

The simulator retains at most 10,000 positions per tracker (its own bound). An update that would store more is reported as a `ValidationError` entry; it runs under a savepoint, so its position, events and membership are all discarded, and the other updates of the request are still applied.

## Tracker consumers

`AssociateTrackerConsumer` links a geofence collection of the same Region and account. A `ConsumerArn` of another Region or account, or one that does not name a geofence collection, answers `ValidationException` (cross-account associations are documented as not supported); a missing collection answers `ResourceNotFoundException`, an existing link `ConflictException` (409), and a sixth link `ServiceQuotaExceededException` (402): the quotas page allows 5 consumers per tracker. `DisassociateTrackerConsumer` answers `ResourceNotFoundException` for a collection that is not linked. `ListTrackerConsumers` is ordered by ARN and pages like the other lists. Deleting a tracker deletes its positions and links; deleting a collection deletes its geofences, membership and links.

## State, isolation and restart

Each team has its own process, SQLite database and token. Collections and trackers stay rows of the shared catalog table, so rows stored by the previous release (with `GeofenceCount` 0 in the stored document) load unchanged and gain geofences, positions and links. Geofences, positions, membership and links reference their collection or tracker row and are deleted with it; every change of one request commits in one transaction. Regions are isolated: names resolve in the request's Region only and events are kept per Region.

## Console

The AWS service catalog view for Amazon Location Service shows a "Geofences and trackers" panel: choose a collection to list its geofences (all pages), save a polygon or circle geofence or delete one; choose a tracker to list its devices' latest positions and linked collections (all pages), send a position, and link or unlink a collection; and load the local event log. Maps, place indexes, route calculators, trackers and collections are created and deleted in the generic resource tabs below it.

## Verification

- Go tests: `internal/aws/catalog/location_test.go`, `location_boundaries_test.go` and `internal/server/location_events_test.go`.
- SDK: `test/e2e/catalog_fixtures/location.json` (run by `test/e2e/aws_catalog_fixtures.py`), and `test/e2e/location_tracking.py`, which drives geofences, filtering, events, paging and a restart against the built binary. No CI step runs `location_tracking.py`; it is run by hand.
- Console helpers: `tools/console/test/location-tracking.test.mjs`.
- Formal model: `formal/LocationGeofenceEvents.tla` checks the ENTER and EXIT transitions against the retained membership, refusal without side effects, authorization, the event and position bounds and Region isolation, with geometry abstracted. It is a bounded model, not a proof of the implementation.
