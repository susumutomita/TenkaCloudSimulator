# Google Cloud Interconnect location discovery

Use the Google Cloud service catalog in the simulator's Material console. Choose **Compute Engine** and **interconnectRemoteLocations**, open a provider row, then choose one of its Google Cloud facilities. The console retrieves the paired facility from the same local Compute endpoint the SDK uses. In Scalar, open the Compute Engine document and send `interconnectRemoteLocations.get` or `interconnectLocations.get`. The examples use the default simulator project.

## Directory and provenance

The read-only directory contains selected facts from Google's published tables, last updated November 10, 2026 and retrieved November 29, 2026. The table records the names Google uses on its side. Each paired Google facility has an edge availability domain in its published resource name. The two global collections have the same public facts for each authorized project.

| City | Dedicated facilities | Cross-Cloud remote location | Provider |
| --- | --- | --- | --- |
| Johannesburg | `jnb-zone1-850`, `jnb-zone2-850` | `aws-tejb1` | Amazon Web Services |
| Osaka | `kix-zone1-1791`, `kix-zone2-1791` | `aws-eqos1` | Amazon Web Services |
| Osaka | `kix-zone1-1791`, `kix-zone2-1791` | `azure-equinix-osaka-os1` | Microsoft Azure |
| Tokyo | `nrt-zone1-1893`, `nrt-zone2-1893` | `azure-equinix-tokyo-ty4` | Microsoft Azure |

[Dedicated colocation directory](https://docs.cloud.google.com/network-connectivity/docs/interconnect/concepts/choosing-colocation-facilities) · [AWS remote names and pairs](https://docs.cloud.google.com/network-connectivity/docs/interconnect/how-to/cci/aws/choose-locations#supported-locations) · [Azure remote names and pairs](https://docs.cloud.google.com/network-connectivity/docs/interconnect/how-to/cci/azure/choose-locations#supported-locations)

## Native workflow

The Google API discovery client can read these operations from its local simulator endpoint. After configuring `compute` with that endpoint and simulator authentication, follow one published pair.

```python
project = "tenkacloud-local"
remote = compute.interconnectRemoteLocations().get(
    project=project, interconnectRemoteLocation="aws-eqos1"
).execute()
for pair in remote["permittedConnections"]:
    name = pair["interconnectLocation"].rsplit("/", 1)[1]
    site = compute.interconnectLocations().get(
        project=project, interconnectLocation=name
    ).execute()
    print(site["city"], site["availabilityZone"])
```

The simulator's existing GCP catalog requires its configured project owner and accepts the configured project ID or number. It exposes the official permission for each request. In Google Cloud, the Compute API must be enabled and callers need the appropriate `compute.interconnectLocations.get/list` or `compute.interconnectRemoteLocations.get/list` permission, for example through Compute Network Viewer. This local provider uses its owner policy and has no live OAuth, API enablement or organization inheritance. [Compute location methods](https://docs.cloud.google.com/compute/docs/reference/rest/v1/interconnectLocations) · [Compute remote location methods](https://docs.cloud.google.com/compute/docs/reference/rest/v1/interconnectRemoteLocations)

Lists use name order and accept `maxResults` from 0 to 500 with zero or omission selecting the default. Send the previous `nextPageToken` with the original project spelling, collection, order and page size. Another team or a restart requires a new first page. The snapshot survives restarts as part of the standalone executable. A missing member returns 404, a foreign project is denied and unsupported filtering or partial-success requests are refused. Reads create no project resources, SQLite rows or billable operations. The local `selfLink` fields use the official resource URL form; send subsequent requests through the local SDK transport.

For #346, choosing a colocation site is the supported stage of the Dedicated Interconnect workflow. The hardware cross-connect, order, port capacity and circuit availability require physical providers. For #348, choosing a compatible remote service and a Google facility is the supported stage. Ordering circuits on both clouds, configuring paid provider services and carrying traffic require resources outside this simulator. Partner Interconnect attachments and Cross-Site Network configuration have separate contracts. [Dedicated workflow](https://docs.cloud.google.com/network-connectivity/docs/interconnect/concepts/dedicated-overview) · [Cross-Cloud workflow](https://docs.cloud.google.com/network-connectivity/docs/interconnect/concepts/cci-overview)
