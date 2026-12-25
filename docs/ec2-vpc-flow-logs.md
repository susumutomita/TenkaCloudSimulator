# VPC flow logs

[Flow logs](https://docs.aws.amazon.com/vpc/latest/userguide/flow-logs.html) of a VPC or subnet
that EC2 created, or of a [network interface](ec2-vpc-interfaces.md), are saved settings. The
simulator carries no traffic between addresses, so it writes no flow log record anywhere, and
`DeliverLogsStatus` is never in an answer. The status `ACTIVE` is the one that AWS gives every
flow log.

| Operation | IAM resources |
| --- | --- |
| [CreateFlowLogs](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateFlowLogs.html) | `vpc-flow-log/*` and each `vpc/<id>`, `subnet/<id>` or `network-interface/<id>`. `iam:PassRole` on the role |
| [DeleteFlowLogs](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteFlowLogs.html) | each `vpc-flow-log/<id>` |
| [DescribeFlowLogs](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeFlowLogs.html) | `*` |

`TrafficType` and one destination are required:

| `LogDestinationType` | Members |
| --- | --- |
| `cloud-watch-logs`, the default | `LogGroupName`, or `LogDestination` with the ARN of the log group. `DeliverLogsPermissionArn` with a role of the account |
| `s3` | `LogDestination` with the ARN of the bucket and an optional folder. `DestinationOptions` is optional |
| `kinesis-data-firehose` | `LogDestination` with the ARN of a stream of the account and Region |

The form of these values is checked, but not whether the log group, the bucket, the stream or
the role exists. AWS checks more, so a setting that works here can fail there.

`MaxAggregationInterval` is 600, the default, or 60. `LogFormat` names
[fields](https://docs.aws.amazon.com/vpc/latest/userguide/flow-log-records.html#flow-logs-fields)
as in `${srcaddr} ${dstaddr}`; the fields for tags and Amazon EKS are refused. A saved flow log
cannot be changed, as in AWS.

As in AWS, one request can name several resources, and `Unsuccessful` lists those that cannot
have the flow log, for example with `FlowLogAlreadyExists` for the same traffic type and
destination. A repeated `ClientToken` answers with the flow logs that it made and that still
exist. Deleting a resource deletes its flow logs.

A resource has at most 250 flow logs, the
[bound](https://docs.aws.amazon.com/vpc/latest/userguide/flow-logs-limitations.html) of AWS. The
simulator allows 1,000 in a Region and 25 resources in a request. Flow logs of transit gateways
and regional NAT gateways and `DeliverCrossAccountRole` answer `UnsupportedOperation`.
