// Which local emulator owns each part of AWS. The simulator uses this policy
// next to an AWS Emulator unless --aws-route or --aws-delegation-policy says
// something else. Copy and change it only for another division.
//
//   principal  Emulator::"aws"    the separately started AWS Emulator
//              Emulator::"tenka"  this simulator
//   action     serve              answer signed API requests
//              provision          create a CloudFormation resource
//              expose             open an optional route
//
// Startup fails unless every service and every resource type has exactly one
// owner. An optional route without a permit stays closed. Show the result:
//   tenkacloud-simulator --print-aws-delegation
//
// Each release of the simulator has the policy for the AWS Emulator that it was
// checked with. This one was checked with revision 8e8ff2d1 of 2026-12-23. The
// emulator does not tell its version, so the simulator cannot compare it.

// The AWS Emulator handles everything by default. That includes Systems Manager,
// so that functions, builds and stacks read the same parameters.
permit (
  principal == Emulator::"aws",
  action in [Action::"serve", Action::"provision"],
  resource
);

// Tenka runs builds, and the AWS Emulator keeps the project definitions.
// "==" moves the service and leaves its separately routable operations.
// "in" would move those operations as well.
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codebuild");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codebuild");

// Tenka runs pipelines next to the builds that they start. The CodePipeline of the
// AWS Emulator cannot run sources from a connection.
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codepipeline");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codepipeline");

// The sources of these pipelines use connections, whose handshake the operator
// of Tenka completes. AWS serves them under two names.
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codeconnections");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codeconnections");
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codestar-connections");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codestar-connections");

// Requests with the credentials of a role reach the AWS Emulator, and Tenka
// evaluates the conditions in policies that the emulator cannot.
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"sts.assumed-roles");
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"iam.policy-conditions");

// The AWS Emulator creates CloudFormation stacks. Tenka fills in what it lacks
// for these types: an AWS managed policy, a public Lambda layer, MFA that allows
// only software tokens, booleans in identity provider details, tags of a scalable
// target, the file copy of AWS CDK's BucketDeployment, the name of an origin
// access identity in a bucket policy, the path in an API Gateway permission,
// updates of a stack with long API paths, function URLs, the builds that a state
// machine starts, published versions of managed rule groups, the logging of a web
// ACL, the pipelines of Tenka's CodePipeline and their notification rules, numbers in
// a CodeBuild project that a template states as text, record sets that share a name,
// changes of the indexes of a table, and changes of the responses of an API method,
// whose helper is Custom::TenkaMethodResponses.
forbid (principal == Emulator::"aws", action == Action::"provision", resource)
when {
  [ResourceType::"AWS::IAM::Role", ResourceType::"AWS::Lambda::Function", ResourceType::"AWS::Cognito::UserPool",
   ResourceType::"AWS::Cognito::UserPoolIdentityProvider", ResourceType::"AWS::ApplicationAutoScaling::ScalableTarget",
   ResourceType::"Custom::CDKBucketDeployment", ResourceType::"AWS::S3::BucketPolicy",
   ResourceType::"AWS::Lambda::Permission", ResourceType::"AWS::ApiGateway::Resource", ResourceType::"AWS::Lambda::Url",
   ResourceType::"AWS::StepFunctions::StateMachine", ResourceType::"AWS::WAFv2::WebACL",
   ResourceType::"AWS::WAFv2::LoggingConfiguration", ResourceType::"AWS::CodePipeline::Pipeline",
   ResourceType::"AWS::CodeStarNotifications::NotificationRule", ResourceType::"AWS::CodeBuild::Project",
   ResourceType::"AWS::Route53::RecordSet", ResourceType::"AWS::DynamoDB::Table",
   ResourceType::"Custom::TenkaMethodResponses"].contains(resource)
};
permit (principal == Emulator::"tenka", action == Action::"provision", resource)
when {
  [ResourceType::"AWS::IAM::Role", ResourceType::"AWS::Lambda::Function", ResourceType::"AWS::Cognito::UserPool",
   ResourceType::"AWS::Cognito::UserPoolIdentityProvider", ResourceType::"AWS::ApplicationAutoScaling::ScalableTarget",
   ResourceType::"Custom::CDKBucketDeployment", ResourceType::"AWS::S3::BucketPolicy",
   ResourceType::"AWS::Lambda::Permission", ResourceType::"AWS::ApiGateway::Resource", ResourceType::"AWS::Lambda::Url",
   ResourceType::"AWS::StepFunctions::StateMachine", ResourceType::"AWS::WAFv2::WebACL",
   ResourceType::"AWS::WAFv2::LoggingConfiguration", ResourceType::"AWS::CodePipeline::Pipeline",
   ResourceType::"AWS::CodeStarNotifications::NotificationRule", ResourceType::"AWS::CodeBuild::Project",
   ResourceType::"AWS::Route53::RecordSet", ResourceType::"AWS::DynamoDB::Table",
   ResourceType::"Custom::TenkaMethodResponses"].contains(resource)
};
