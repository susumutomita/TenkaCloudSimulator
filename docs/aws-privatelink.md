# AWS PrivateLink

The simulator serves VPC endpoint services in front of local Network Load Balancers, the principals that may connect to them, interface endpoints to such a service, and one local path on which a request crosses an available endpoint and reaches the target of the load balancer. Nothing leaves the process: no network interface, IP address or DNS record is created.

The operations belong to Amazon EC2: the EC2 Query endpoint, `ec2` signing name, error envelope, `DryRun`, tags and filters. Names, members and states come from the botocore 1.41.6 model that the catalog embeds (`ec2`, API version 2016-11-15), the API reference, the [EC2 error codes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/errors-overview.html), the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonec2.html) and the [AWS PrivateLink guide](https://docs.aws.amazon.com/vpc/latest/privatelink/concepts.html).

| Operation | IAM action, resource | Local behaviour |
| --- | --- | --- |
| [CreateVpcEndpointServiceConfiguration](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpcEndpointServiceConfiguration.html) | the action of the same name, `vpc-endpoint-service/*` (the new service) | One or more local Network Load Balancers. `AcceptanceRequired` is true unless the request says false. The Availability Zones of the service are those of its load balancers. |
| [DescribeVpcEndpointServiceConfigurations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcEndpointServiceConfigurations.html), [DescribeVpcEndpointServices](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcEndpointServices.html) | the action of the same name, `*` | The services as the provider and as a consumer sees them. The one local account owns them all; AWS's own services are not listed because no endpoint can reach them. |
| [ModifyVpcEndpointServiceConfiguration](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVpcEndpointServiceConfiguration.html) | the action of the same name, the service | Changes `AcceptanceRequired` for later connections, and adds or removes load balancers. None can be removed while endpoints are connected (`ExistingVpcEndpointConnections`). |
| [DeleteVpcEndpointServiceConfigurations](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVpcEndpointServiceConfigurations.html) | the action of the same name, each service | A service with pending or available connections stays and is reported in `Unsuccessful`. |
| [ModifyVpcEndpointServicePermissions](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVpcEndpointServicePermissions.html), [DescribeVpcEndpointServicePermissions](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcEndpointServicePermissions.html) | the action of the same name, the service | Allowed principals: `*`, or the ARN of the account root, a user or a role of the local account. |
| [CreateVpcEndpoint](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVpcEndpoint.html) | `ec2:CreateVpcEndpoint` on `vpc-endpoint/*`, the VPC, each subnet and each security group | `VpcEndpointType=Interface` to a local endpoint service. |
| [DescribeVpcEndpoints](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcEndpoints.html), [DescribeVpcEndpointConnections](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVpcEndpointConnections.html) | the action of the same name, `*` | The same stored endpoint, as its owner and as the owner of the service sees it. Firewall endpoints of [AWS Network Firewall](aws-network-firewall.md#firewall-status) are not listed. |
| [ModifyVpcEndpoint](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVpcEndpoint.html) | `ec2:ModifyVpcEndpoint` on the endpoint and each named subnet and security group | Adds and removes subnets and security groups; at least one of each remains. |
| [DeleteVpcEndpoints](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVpcEndpoints.html) | the action of the same name, each endpoint | Removes the endpoint at once, in any state. |
| [AcceptVpcEndpointConnections](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AcceptVpcEndpointConnections.html), [RejectVpcEndpointConnections](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_RejectVpcEndpointConnections.html) | the action of the same name, the service | Accept: a pending connection becomes `available`. Reject: a pending or available connection becomes `rejected`. |

Creating with tags also needs `ec2:CreateTags` on the new resource. `CreateTags` and `DeleteTags` change the tags of services, permissions and endpoints, by the [rules of the other EC2 resources](ec2-read-discovery.md#native-vpc-tag-editing). Operations that take several identifiers accept at most 25, change them in one transaction and report the ones they refuse in `Unsuccessful`.

## Rules

- "By default, your endpoint service is not available to service consumers." A caller that no allowed principal of the service covers gets `InvalidServiceName`, also in the account that owns the service. Removing a principal does not affect existing connections.
- "A Network Load Balancer can be associated with a single endpoint service" (`InvalidParameter`).
- An endpoint needs EC2-managed subnets of its VPC, one per Availability Zone and each in a zone of the service, and at least one security group: a simulator VPC has no default subnet or group. The subnets and groups cannot be deleted while the endpoint uses them (`DependencyViolation`), and a load balancer not while a service does (`ResourceInUse`).
- A rejected endpoint stays until its owner deletes it. It is no longer listed as a connection once its service is deleted.
- Local limits: 20 services, 50 endpoints and 50 principals per service, in each Region.

## A request through an endpoint

```
curl -i -H "X-Simulator-Token: $TOKEN" \
  http://127.0.0.1:$PORT/_privatelink/us-east-1/<VPC endpoint ID>/<listener port>/<path>
```

This stands for a connection to the DNS name of the endpoint, which exists only inside the consumer's VPC. The path uses the simulator's own listener; no other port is opened. The request goes to a TCP listener of the service's [Network Load Balancer](elb.md#network-load-balancers), from there to the Application Load Balancer that is its target, and to that load balancer's fixed response or registered Lambda function. With several load balancers the first one in an Availability Zone of the endpoint is used; AWS picks one at random.

The local access token is required. No IAM action is evaluated on this path, because the authorization reference has none for the traffic of an endpoint: IAM and the allowed principals decide who may create the endpoint, the provider accepts it, and the Lambda function still needs its own permission for Elastic Load Balancing.

| Answer | When |
| --- | --- |
| The target's status and body | The endpoint is `available`. |
| 503 | The endpoint is `pendingAcceptance` or `rejected`, or the load balancer has no registered target. |
| 404 | No such endpoint in the Region of the path, or no listener on the port. |

`X-Simulator-PrivateLink-Reason` says what the simulator found.

## Not done

- Gateway endpoints and endpoints of AWS services, Gateway Load Balancer, Resource and ServiceNetwork endpoints; endpoint policies; private DNS names; IPv6; access from other Regions; connection notifications. Their operations answer `UnsupportedOperation`, and their members are refused.
- Security groups are stored and checked for existence; they do not filter requests. No network interface IDs are reported. DNS names end in `.vpce.simulator.invalid` and do not resolve.
- A pending connection does not expire. Principals of other accounts are refused, because the simulator has one account.
- Not verified against AWS: the error for removing a principal that is not allowed, and for accepting a connection that is not pending (`InvalidState` here).
