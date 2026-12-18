# AWS IoT FleetWise

AWS IoT FleetWise stores signal catalogs, vehicle models (model manifests), decoder manifests, vehicles, fleets and campaigns, and checks each against the others. Nothing is collected. The pinned model has no telemetry ingestion operation, no Edge Agent checks in, and campaigns are never deployed, so no data reaches Amazon S3 or Amazon Timestream. Each team runs its own process, SQLite database and token authority, and every resource belongs to one Region.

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

IAM actions are `iotfleetwise:<Operation>` on the resource ARNs the service authorization reference gives. Authorization happens before the simulator reveals whether a resource exists. A denial answers HTTP 400 `AccessDeniedException`, as the Errors sections of the API reference give it. `ResourceNotFoundException`, `ConflictException` and `LimitExceededException` carry the members the model requires. A referenced catalog, model, decoder manifest or fleet must be in the request's Region; another Region's ARN answers `ResourceNotFoundException`.

## Console and checks

Open **AWS service catalog**, select **AWS IoT FleetWise**, open the **Campaigns** tab and choose a campaign. The **Campaign state** panel reads the campaign with `GetCampaign`. It offers only the status moves `UpdateCampaign` accepts from the current status, and it reads the campaign again after each move.

`test/e2e/iotfleetwise_campaigns.py` drives the manifests, the vehicle and fleet, and the console campaign moves across a restart against a built binary. Run it by hand, because no CI step runs it:

```
CHROMIUM_EXECUTABLE=... PYTHONPATH=test/e2e python3 -B test/e2e/iotfleetwise_campaigns.py
```

`test/e2e/catalog_fixtures/iotfleetwise.json` exercises every bound operation with boto3. `formal/FleetWiseVehicles.tla` is a finite model of the manifest, vehicle, fleet and campaign rules. It is not a proof of the Go code.

## Remaining for issue #156

Issue #156 asks for a bounded telemetry fixture to be ingested and checked against the collection configuration. In AWS, telemetry reaches the service only through the Edge Agent on the vehicle, over MQTT; the control-plane API has no ingestion operation, and the simulator does not invent one. The simulator collects and delivers nothing, so ingestion remains open for the issue.
