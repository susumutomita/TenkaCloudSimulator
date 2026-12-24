# AWS IoT FleetWise

AWS IoT FleetWise stores signal catalogs, vehicle models (model manifests), decoder manifests, vehicles, fleets and campaigns, and checks each against the others. No vehicle connects: the pinned model has no telemetry ingestion operation, no Edge Agent checks in, and campaigns are never deployed. Instead, the simulator's operator can [supply telemetry of a vehicle](#telemetry-supplied-by-the-operator), and the running campaigns deliver what they collect from it to Amazon S3 or Amazon Timestream. Each team runs its own process, SQLite database and token authority, and every resource belongs to one Region.

AWS IoT FleetWise is no longer open to new customers; existing customers can continue to use it, and no shutdown date is given (the availability notice at the top of each API reference page, for example [GetVehicle](https://docs.aws.amazon.com/iot-fleetwise/latest/APIReference/API_GetVehicle.html)). The simulator answers as for an existing customer, so creation works. This is a stated difference from what a new AWS account would see. The API is JSON 1.0 with the target prefix `IoTAutobahnControlPlane`. The SDK and Scalar send it with `X-Amz-Target`, so no `X-Simulator-Service` header is needed. [API reference](https://docs.aws.amazon.com/iot-fleetwise/latest/APIReference/Welcome.html)

| Operations | Behavior |
| --- | --- |
| CreateSignalCatalog, GetSignalCatalog, ListSignalCatalogs, UpdateSignalCatalog, DeleteSignalCatalog, ListSignalCatalogNodes | Nodes can be branches, sensors, actuators or attributes. Custom structs, custom properties, `STRUCT` data types and `structFullyQualifiedName` are refused with `ValidationException`. A Region holds one catalog, and a catalog holds at most 5000 nodes (documented quotas). `UpdateSignalCatalog` adds, updates and removes nodes in one transaction. It refuses with `InvalidNodeException` a node that is missing or already present. It also refuses to remove or retype a node that a vehicle model uses, or that a campaign names as a signal to collect or an extra dimension. Wildcard names hold no node. This is a simulator choice. |
| CreateModelManifest, GetModelManifest, ListModelManifests, UpdateModelManifest, DeleteModelManifest, ListModelManifestNodes | A model starts `DRAFT`, and its nodes must be nodes of its catalog (otherwise `InvalidSignalsException`). Only a `DRAFT` model can be edited. A model that vehicles use cannot be updated (`ConflictException`). A node that one of the model's decoder manifests decodes cannot be removed (`InvalidSignalsException`, a simulator choice). A Region holds at most 150 models. |
| CreateDecoderManifest, GetDecoderManifest, ListDecoderManifests, UpdateDecoderManifest, DeleteDecoderManifest, ListDecoderManifestSignals, ListDecoderManifestNetworkInterfaces | Decoders are CAN and OBD II signals on network interfaces of the matching type. Vehicle middleware, custom decoding and `defaultForUnmappedSignals` are refused. Failures answer `DecoderManifestValidationException` with the modeled reason. A manifest becomes `ACTIVE` only when every sensor and actuator of its model has a decoder. A model has at most 100 decoder manifests. |
| CreateVehicle, GetVehicle, ListVehicles, UpdateVehicle, DeleteVehicle, GetVehicleStatus | A vehicle needs an `ACTIVE` model and an `ACTIVE` decoder manifest of that model that decodes every sensor and actuator the model has now. Its attributes must be attribute nodes of the model. `CreateIotThing` (the default) creates the AWS IoT thing of the same name in the same transaction; `ValidateIotThingExists` requires that thing to exist. `DeleteVehicle` leaves the thing. `UpdateVehicle` overwrites or merges attributes according to `attributeUpdateMode`. |
| CreateFleet, GetFleet, ListFleets, UpdateFleet, DeleteFleet, AssociateVehicleFleet, DisassociateVehicleFleet, ListVehiclesInFleet, ListFleetsForVehicle | Membership changes are authorized on both the fleet ARN and the vehicle ARN. A fleet holds at most 2000 vehicles. Deleting a fleet that still has vehicles answers `ValidationException`. A vehicle or fleet that a campaign targets cannot be deleted until the campaign is deleted (`ValidationException`, a simulator choice). |
| CreateCampaign, GetCampaign, ListCampaigns, UpdateCampaign, DeleteCampaign | A campaign targets a vehicle or a fleet in the same Region. Creation checks `iotfleetwise:CreateCampaign` on the campaign, target and signal catalog ARNs per the [AWS IAM service reference](https://servicereference.us-east-1.amazonaws.com/v1/iotfleetwise/iotfleetwise.json). Its signals must be sensors, actuators or attributes of its catalog; wildcard names are stored unchecked. A campaign has at most 500 signals, and a Region at most 20 campaigns. A Timestream destination's execution role needs `iam:PassRole`. MQTT destinations, data partitions and signal fetching are refused. A new campaign starts in `WAITING_FOR_APPROVAL`. `APPROVE` moves it to `RUNNING`, `SUSPEND` moves it from `RUNNING` to `SUSPENDED`, and `RESUME` moves it back to `RUNNING`. Any other move answers `ValidationException`. Deleting a missing campaign answers `ResourceNotFoundException`, which `DeleteCampaign` models. The other deletes model no not-found error and succeed. |
| TagResource, UntagResource, ListTagsForResource | Tags on every resource ARN. A create with tags also needs `iotfleetwise:TagResource`. |

The full list of bounds, and of the operations that return HTTP 501 `UnknownOperationException`, is in [the catalog reference](aws-catalog-services.md). That list includes `RegisterAccount`, the encryption and logging settings, state templates, the import operations and the batch vehicle operations.

## Authorization and errors

IAM actions are `iotfleetwise:<Operation>` on the resource ARNs the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/iotfleetwise/iotfleetwise.json) gives. A create also checks its action on every resource the request references: `CreateFleet` and `CreateModelManifest` on the signal catalog, `CreateDecoderManifest` on the model manifest, `CreateVehicle` on the model and decoder manifests, and `CreateCampaign` on the target and the signal catalog. `UpdateVehicle` checks the manifests it names. Authorization happens before the simulator reveals whether a resource exists. A denial answers HTTP 400 `AccessDeniedException`, as the Errors sections of the API reference give it. `ResourceNotFoundException`, `ConflictException` and `LimitExceededException` carry the members the model requires. A referenced catalog, model, decoder manifest or fleet must be in the request's Region; another Region's ARN answers `ResourceNotFoundException`.

## Telemetry supplied by the operator

In AWS, the [Edge Agent](https://docs.aws.amazon.com/iot-fleetwise/latest/developerguide/campaigns.html) in the vehicle decodes the signals, applies the campaigns deployed to it and sends what they collect over MQTT. The simulator has no Edge Agent, so `POST /_simulator/v1/iotfleetwise/telemetry` takes their place. It is a control of the simulator, not an AWS API. Only the team operator acting as the administrator may call it: a participant token, an operator who selected a participant identity, and a console session get 403.

```json
{"region": "us-east-1", "vehicleName": "car-1", "samples": [
  {"signal": "Vehicle.Speed", "timeMs": 1798000000000, "value": 120.5},
  {"signal": "Vehicle.Door", "timeMs": 1798000000000, "value": false}]}
```

A fixture has 1 to 1,000 samples in a body of at most 1 MiB. It is refused as a whole, and nothing is stored, when a signal is not decoded by the vehicle's decoder manifest, a time is in the future, a signal has two values at one time, or a value does not fit the signal's data type. Integers, `FLOAT`, `DOUBLE`, `BOOLEAN` and non-empty `STRING` values are taken; arrays and `UNIX_TIMESTAMP` are refused, and a `UINT64` must fit a signed 64-bit integer. An unknown vehicle is 404. The fixture itself is not stored, and nothing carries over to the next one.

Each campaign that targets the vehicle, or a fleet it belongs to, is then applied as it is at the time of the request:

- Only a `RUNNING` campaign collects, and only samples from `startTime` until `expiryTime`.
- It collects only its `signalsToCollect`. In a wildcard name, `*` stands for any characters; an exact name applies before a wildcard. A sample that follows the last collected one of the signal within `minimumSamplingIntervalMs` is dropped. Of each collection event, the newest `maxSampleCount` samples of a signal remain.
- A time-based scheme makes one collection event for each `periodMs`, counted from `startTime`, in which the campaign has a sample.
- A condition-based scheme makes an event at each sample time at which the expression holds, and collects until `postTriggerCollectionDuration` later. With `RISING_EDGE` the expression must not have held at the previous sample time. `minimumTriggerIntervalMs` is the least time between two events. The expression is not met until every signal it names has a value.
- An [expression](https://docs.aws.amazon.com/iot-fleetwise/latest/developerguide/logical-expression.html) may use ``$variable.`<signal>` `` for numeric and Boolean signals, decimal numbers, `true`, `false`, parentheses and `+ - * / < <= > >= == != && || !`. A campaign with any other expression (functions, strings) collects nothing.

These are the simulator's rules, written from the developer guide and the API reference. The Edge Agent's buffering is not reproduced: samples from before a trigger are never collected.

The collected rows have the columns the guide documents for [Timestream and Amazon S3](https://docs.aws.amazon.com/iot-fleetwise/latest/developerguide/process-visualize-data.html): `eventId`, `vehicleName`, `name` (the campaign), `time`, `measure_name` and one measure value.

| Destination | What is written | What must exist |
| --- | --- | --- |
| `s3Config` | One object of JSON lines per fixture at `<prefix>/processed-data/year=YYYY/month=MM/day=DD/hour=HH/part-0000-<id>.json.gz`, or `.json` with `storageCompressionFormat` `NONE`. `time` is in milliseconds since the epoch. The JSON layout, the time format and the file ending are the simulator's choice. | `dataFormat` `JSON`; `PARQUET`, the default, is not written. The bucket must exist in the Region. AWS also needs a [bucket policy](https://docs.aws.amazon.com/iot-fleetwise/latest/developerguide/controlling-access.html) for `iotfleetwise.amazonaws.com`; the local Amazon S3 has no bucket policies, so none is evaluated. |
| `timestreamConfig` | One single-measure record per row, by the rules of the local [WriteRecords](timestream-records.md): samples outside the table's memory store and rows beyond the local limits are rejected. `dataExtraDimensions` become dimensions, named by the attribute, when the vehicle has a value. | The table in the Region, and an execution role that trusts `iotfleetwise.amazonaws.com` without a condition and allows `timestream:WriteRecords` on the table ARN. |

The answer lists every campaign of the vehicle with its `status`, `events`, `collectedRows` and `deliveries`. A delivery has its `destination` (the object written or the table ARN) and `deliveredRows`, the rows really stored. `reason` says why anything is missing. Everything is written in one transaction.

```json
{"vehicleName": "car-1", "campaigns": [{"campaignName": "speeding", "status": "RUNNING", "events": 1, "collectedRows": 1,
  "deliveries": [{"destination": "arn:aws:timestream:us-east-1:000000000000:database/fleet/table/telemetry", "deliveredRows": 1}]}]}
```

Not simulated: diagnostic trouble codes (`diagnosticsMode`), `compression` and `spoolingMode`, which belong to the Edge Agent, and MQTT destinations. `GetVehicleStatus` keeps reporting `READY` for a running campaign, because no vehicle received it.

## Console and checks

Open **AWS service catalog**, select **AWS IoT FleetWise**, open the **Campaigns** tab and choose a campaign. The **Campaign state** panel reads the campaign with `GetCampaign`. It offers only the status moves `UpdateCampaign` accepts from the current status, and it reads the campaign again after each move.

`test/e2e/iotfleetwise_campaigns.py` drives the manifests, the vehicle and fleet, and the console campaign moves across a restart against a built binary. Run it by hand, because no CI step runs it:

```
CHROMIUM_EXECUTABLE=... PYTHONPATH=test/e2e python3 -B test/e2e/iotfleetwise_campaigns.py
```

`internal/server/iotfleetwise_telemetry_test.go` sends telemetry through the whole server into Amazon S3 and Amazon Timestream, and `TestA2ICompletionIsOperatorOnly` checks that no participant reaches an operator control. `test/e2e/catalog_fixtures/iotfleetwise.json` exercises every bound operation with boto3. `formal/FleetWiseVehicles.tla` is a finite model of the manifest, vehicle, fleet and campaign rules. It is not a proof of the Go code.
