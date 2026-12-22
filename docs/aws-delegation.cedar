// Which local emulator owns each part of AWS.
//
//   principal  Emulator::"aws"    the separately started AWS Emulator
//              Emulator::"tenka"  this simulator
//   action     serve              answer signed API requests
//              provision          create a CloudFormation resource
//              expose             open an optional route
//
// Startup fails unless every service and every resource type has exactly one
// owner. An optional route without a permit stays closed. Show the result:
//   tenkacloud-simulator --aws-delegation-policy docs/aws-delegation.cedar --print-aws-delegation

// The AWS Emulator handles everything by default.
permit (
  principal == Emulator::"aws",
  action in [Action::"serve", Action::"provision"],
  resource
);

// Tenka answers Systems Manager calls. Delete this pair of statements to give
// the service back to the AWS Emulator. No code changes.
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"ssm");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"ssm");

// Tenka runs builds, and the AWS Emulator keeps the project definitions.
// "==" moves the service and leaves its separately routable operations.
// "in" would move those operations as well.
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codebuild");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codebuild");
