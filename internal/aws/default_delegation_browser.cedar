
// With --aws-sdk-dir and a state in memory, browsers can open the CloudFront
// distributions and sign in to Cognito, also through an identity provider.
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"cloudfront.viewers");
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"browser.endpoints");
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"cognito.federation");
forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::CloudFront::Distribution");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::CloudFront::Distribution");
