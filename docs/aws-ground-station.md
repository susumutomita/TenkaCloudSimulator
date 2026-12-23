# AWS Ground Station

The simulator keeps configs, mission profiles and contacts as records of the team. It has no antenna and no satellite: nothing is tracked, no data is transferred, and no contact ever becomes a pass. Operations, members and errors come from the pinned botocore 1.41.6 model `groundstation`. The generated [service table](aws-catalog-services.md) lists every served operation; this page covers satellites, ground stations and contacts.

## Synthetic satellites and ground stations

No operation of the API creates a satellite or a ground station, so the simulator has none of its own. The operator supplies synthetic ones at start-up:

```
tenkacloud-simulator --ground-station-data-file stations.json
```

```json
{
  "groundStations": [
    {"groundStationId": "synthetic-1", "groundStationName": "Synthetic Station 1", "region": "us-east-1"}
  ],
  "satellites": [
    {"satelliteId": "0f1e2d3c-aaaa-4bbb-8ccc-111122223333", "noradSatelliteID": 99999, "groundStations": ["synthetic-1"]}
  ]
}
```

- The file is one JSON object of at most 1 MiB in a regular file. Each record has exactly the members shown, in the official shape. A satellite names, by `groundStationId`, the listed stations that it is on-boarded to.
- The file is read once. An invalid file stops the start, and nothing of it is loaded. Participants cannot supply or change these records through any API.
- Every Region lists the same records, and `satelliteArn` carries the Region of the request. Without the flag the lists are empty.

## Operations

| Operation | IAM action and resource | Behavior |
| --- | --- | --- |
| [ListSatellites](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_ListSatellites.html) | `groundstation:ListSatellites` on `*` | The operator's satellites. |
| [GetSatellite](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_GetSatellite.html) | `groundstation:GetSatellite` on the satellite ARN | One satellite, without `currentEphemeris`. |
| [ListGroundStations](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_ListGroundStations.html) | `groundstation:ListGroundStations` on `*` | The operator's stations. `satelliteId` selects the stations of one satellite; an unknown ID gives an empty list. |
| [ReserveContact](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_ReserveContact.html) | `groundstation:ReserveContact` on `*` | Stores a `SCHEDULED` contact for a mission profile of the Region, a satellite, and the name of a station that the satellite is on-boarded to. |
| [DescribeContact](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_DescribeContact.html) | `groundstation:DescribeContact` on the contact ARN | The contact as it is at the simulator's clock. |
| [ListContacts](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_ListContacts.html) | `groundstation:ListContacts` on `*` | The contacts in one of the statuses that lie within `startTime` and `endTime`, optionally of one station, satellite or mission profile. |
| [CancelContact](https://docs.aws.amazon.com/ground-station/latest/APIReference/API_CancelContact.html) | `groundstation:CancelContact` on the contact ARN | Changes a `SCHEDULED` contact to `CANCELLED`. |

## Contact status

| Status | When |
| --- | --- |
| `SCHEDULED` | From the reservation until the start time. |
| `CANCELLED` | After CancelContact. |
| `AWS_FAILED` | From the start time on, with an `errorMessage` that says that the simulator has no antenna. |

The [contact lifecycle](https://docs.aws.amazon.com/ground-station/latest/ug/contacts.lifecycle.html) gives `FAILED` for a problem in the customer's resource configuration and `AWS_FAILED` for a problem in the service. The missing antenna is a problem of the service, so the simulator answers `AWS_FAILED`. As in AWS, a contact cannot leave `CANCELLED` or `AWS_FAILED`. The simulator never answers `PREPASS`, `PASS`, `POSTPASS` or `COMPLETED`.

## Limits

- The [default quotas](https://docs.aws.amazon.com/general/latest/gr/gs.html) apply: a contact starts at most 7 days ahead and lasts at most 20 minutes, and a Region holds at most 100 scheduled contacts and 1,000 scheduled minutes. More answers `ResourceLimitExceededException`.
- These are the simulator's own rules: a Region keeps at most 1,000 contacts of any status and removes none; cancellation is immediate, without the `CANCELLING` status; ListContacts leaves out a contact that is only partly in the requested range, because the API documents no rule for it.
- The simulator computes no trajectory. It does not check that the satellite is visible or that the station is free, so contacts may overlap. A contact has no pre-pass, post-pass or visibility time, no elevation and no dataflow list.
- As in AWS, a later change or deletion of the mission profile does not change a reserved contact.

## Not implemented

- ListContacts with the status `AVAILABLE` answers `InvalidParameterException`, because finding available contacts needs a trajectory.
- `trackingOverrides` of ReserveContact and the `ephemeris` filter of ListContacts are refused, because ephemerides are not served. ReserveContact therefore always needs `satelliteArn`.
- Ephemerides, dataflow endpoint groups, GetMinuteUsage and the agent operations answer HTTP 501 `UnknownOperationException`.
- No EventBridge event is sent when a contact changes its status.
