#!/usr/bin/env bash
# Run only against an ephemeral, isolated provider built with the supplied layer.
set -euo pipefail
umask 077
simulator=${1:?provide the simulator path}
image=${2:?provide a local image}
layer=$(jq -er .arn "${3:?provide a layer descriptor}")
[[ "$layer" =~ ^arn:aws:lambda:([a-z0-9-]+):[0-9]{12}:layer:[_A-Za-z0-9-]+:[1-9][0-9]*$ ]]
region=${BASH_REMATCH[1]}
work=$(mktemp -d "$PWD/.provider-test.XXXXXXXX")
cleanup() {
  if [[ -n ${pid:-} ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  if [[ -n ${container:-} ]]; then docker stop "$container" >/dev/null; fi
  rm -rf -- "$work"
}
trap cleanup EXIT
port=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
home="$work/home"
emu="$home/.aws/emulator/$port"
sdk="$work/sdk"
mkdir -p "$home/.aws/emulator"
container=$(docker run --rm -d --pull=never --network "${TEST_NETWORK:-bridge}" \
  -p "127.0.0.1:$port:$port" --user "$(id -u):$(id -g)" --memory=2g \
  -e HOME="$home" -v "$home/.aws/emulator:$home/.aws/emulator" "$image" -p "$port")
for _ in {1..100}; do
  if [[ -f "$emu/ca.pem" ]] && curl --noproxy '*' -fs --cacert "$emu/ca.pem" \
    "https://127.0.0.1:$port/__admin/health" >/dev/null; then break; fi
  sleep 0.2
done
# The policy leaves the types to test to the emulator. With the same routes as
# flags, Tenka would complete them.
cat > "$work/owners.cedar" <<'EOF'
permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"sts.assumed-roles");
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"wafv2.cloudfront");
permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"cloudformation.resources");
EOF
env -i HOME="$work" PATH="$PATH" "$simulator" --listen 127.0.0.1:0 --state :memory: \
  --token-file "$work/token" --aws-emulator-dir "$emu" --aws-sdk-dir "$sdk" \
  --aws-delegation-policy "$work/owners.cedar" >"$work/router.log" 2>&1 &
pid=$!
for _ in {1..100}; do
  [[ -s "$sdk/endpoint" ]] && break
  sleep 0.1
done
endpoint=$(cat "$sdk/endpoint")
[[ "$endpoint" =~ ^https://127\.0\.0\.1:[1-9][0-9]{0,4}$ ]]
cd "$work"
sdk_call() {
  env -i PATH="$PATH" HOME="$work" AWS_EC2_METADATA_DISABLED=true AWS_PAGER="" \
    AWS_CONFIG_FILE="$sdk/config" AWS_SHARED_CREDENTIALS_FILE="$sdk/emulator_credentials" \
    AWS_CA_BUNDLE="$sdk/ca.pem" NO_PROXY=127.0.0.1 HTTPS_PROXY=http://127.0.0.1:1 \
    HTTP_PROXY=http://127.0.0.1:1 aws --region "$region" --endpoint-url "$endpoint" "$@"
}
policy=arn:aws:iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy
sdk_call iam get-policy-version --policy-arn "$policy" --version-id v1 |
  jq -e '.PolicyVersion.Document.Statement | length==2 and .[0].Action=="logs:CreateLogGroup" and
     .[1].Action==["logs:CreateLogStream","logs:PutLogEvents"] and
     .[1].Resource=="arn:aws:logs:*:*:log-group:/aws/lambda-insights:*"' >/dev/null
if sdk_call iam get-policy --policy-arn "${policy}Missing" >missing 2>&1; then exit 1; fi
grep -q NoSuchEntity missing
if sdk_call cognito-idp create-user-pool --pool-name no-factor --mfa-configuration ON >invalid 2>&1; then exit 1; fi
grep -q InvalidParameterException invalid
echo "IAM policy scope and negative controls passed"
jq -n --arg policy "$policy" --arg layer "$layer" '{
  Resources:{
    Execution:{Type:"AWS::IAM::Role",Properties:{
      AssumeRolePolicyDocument:{Version:"2012-10-17",Statement:[
        {Effect:"Allow",Principal:{Service:"lambda.amazonaws.com"},Action:"sts:AssumeRole"}]},
      ManagedPolicyArns:[$policy]}},
    Members:{Type:"AWS::Cognito::UserPool",Properties:{MfaConfiguration:"ON",EnabledMfas:["SOFTWARE_TOKEN_MFA"]}},
    Directory:{Type:"AWS::Cognito::UserPoolIdentityProvider",Properties:{
      UserPoolId:{Ref:"Members"},ProviderName:"ReadingRoom",ProviderType:"SAML",
      ProviderDetails:{MetadataURL:"https://127.0.0.1:24680/metadata",IDPInit:false,IDPSignout:true,EncryptedResponses:false}}},
    Client:{Type:"AWS::Cognito::UserPoolClient",Properties:{UserPoolId:{Ref:"Members"}}},
    Guests:{Type:"AWS::Cognito::UserPool",Properties:{MfaConfiguration:"OPTIONAL",EnabledMfas:["SOFTWARE_TOKEN_MFA"]}},
    Short:{Type:"AWS::Lambda::Function",Properties:{Role:{"Fn::GetAtt":["Execution","Arn"]},
      Timeout:1,Runtime:"python3.13",Handler:"index.handler",Code:{ZipFile:"import time\ndef handler(event, context):\n    time.sleep(4)\n    return 1"}}},
    Lookup:{Type:"AWS::Lambda::Function",Properties:{Role:{"Fn::GetAtt":["Execution","Arn"]},Layers:[$layer],
      Runtime:"python3.13",Handler:"index.handler",Code:{ZipFile:"def handler(event, context): return len(event)"}}}
  }
}' > example.json
bucket=library-assets
sdk_call s3api create-bucket --bucket "$bucket" >/dev/null
deploy() {
  sdk_call s3api put-object --bucket "$bucket" --key "$1.json" --body "$1.json" >/dev/null
  sdk_call cloudformation create-stack --stack-name "$1" --capabilities CAPABILITY_IAM \
    --template-url "https://$bucket.s3.$region.amazonaws.com/$1.json" >/dev/null
  for _ in {1..60}; do
    status=$(sdk_call cloudformation describe-stacks --stack-name "$1" --query 'Stacks[0].StackStatus' --output text)
    [[ "$status" == *_IN_PROGRESS ]] || break
    sleep 1
  done
  echo "$1 $status"
  [[ "$status" == "$2" ]]
}
deploy example CREATE_COMPLETE
sdk_call cloudformation list-stack-resources --stack-name example >resources.json
physical() {
  jq -er --arg key "$1" '.StackResourceSummaries[]|select(.LogicalResourceId==$key)|.PhysicalResourceId' resources.json
}
sdk_call iam list-attached-role-policies --role-name "$(physical Execution)" |
  jq -e --arg p "$policy" 'any(.AttachedPolicies[]; .PolicyArn==$p)' >/dev/null
for mode in Members:ON Guests:OPTIONAL; do
  sdk_call cognito-idp get-user-pool-mfa-config --user-pool-id "$(physical "${mode%:*}")" |
    jq -e --arg m "${mode#*:}" '.MfaConfiguration==$m and .SoftwareTokenMfaConfiguration.Enabled==true and
      .SmsMfaConfiguration==null' >/dev/null
done
sdk_call cognito-idp list-user-pool-clients --user-pool-id "$(physical Members)" |
  jq -e --arg id "$(physical Client)" 'any(.UserPoolClients[]; .ClientId==$id)' >/dev/null
sdk_call cognito-idp describe-identity-provider --user-pool-id "$(physical Members)" --provider-name ReadingRoom |
  jq -e '.IdentityProvider.ProviderDetails | .IDPInit=="false" and .IDPSignout=="true" and
    .EncryptedResponses=="false" and .MetadataURL=="https://127.0.0.1:24680/metadata"' >/dev/null
echo "Role attachment, layer, TOTP, SAML provider properties and client passed"
sdk_call lambda invoke --function-name "$(physical Short)" short-output.json |
  jq -e '.FunctionError != null' >/dev/null
jq -e '(.errorMessage // "")|test("timed out"; "i")' short-output.json >/dev/null
echo "Short function timeout still enforced"
unknown_version=999999
if [[ "${layer##*:}" == "$unknown_version" ]]; then unknown_version=999998; fi
jq --arg invalid "${layer%:*}:$unknown_version" 'del(.Resources.Directory,.Resources.Short,.Resources.Members,.Resources.Guests,.Resources.Client) |
   .Resources.Lookup.Properties.Layers=[$invalid]' example.json >unknown.json
deploy unknown ROLLBACK_COMPLETE
sdk_call cloudformation describe-stack-events --stack-name unknown |
  jq -e 'any(.StackEvents[]; .ResourceType=="AWS::Lambda::Function" and .ResourceStatus=="CREATE_FAILED"
    and (.ResourceStatusReason|contains("does not exist")))' >/dev/null
echo "Unknown layer rejected"

# The function returns normally but deliberately never sends a provider
# callback. Only the CloudFormation deadline can complete these operations.
check_callback_wait() {
  local name=$1 seconds=$2
  jq --arg seconds "$seconds" '
    {Resources:{Execution:.Resources.Execution,Lookup:.Resources.Lookup,
      Receipt:{Type:"Custom::Receipt",Properties:{ServiceToken:{"Fn::GetAtt":["Lookup","Arn"]}}}}}
    | if $seconds == "" then . else .Resources.Receipt.Properties.ServiceTimeout=$seconds end
  ' example.json > "$name.json"
  sdk_call s3api put-object --bucket "$bucket" --key "$name.json" --body "$name.json" >/dev/null
  sdk_call cloudformation create-stack --stack-name "$name" --disable-rollback --capabilities CAPABILITY_IAM \
    --template-url "https://$bucket.s3.$region.amazonaws.com/$name.json" >/dev/null
}
check_callback_wait ordinary ""
check_callback_wait brief 2
# Fail well before the generic 90-second window even with CLI startup jitter.
brief_deadline=$((SECONDS + 30))
while :; do
  sdk_call cloudformation describe-stacks --stack-name brief > brief-status.json
  (( SECONDS < brief_deadline )) || { echo "Explicit callback timeout was not enforced promptly" >&2; exit 1; }
  if jq -e '.Stacks[0].StackStatus=="CREATE_FAILED"' brief-status.json >/dev/null; then break; fi
  sleep 1
done
check_callback_wait excessive 3601
for _ in {1..45}; do
  sdk_call cloudformation describe-stack-events --stack-name ordinary > ordinary-events.json
  if jq -e 'any(.StackEvents[]; .LogicalResourceId=="Receipt" and .ResourceStatus=="CREATE_IN_PROGRESS")' ordinary-events.json >/dev/null; then break; fi
  sleep 1
done
jq -e 'any(.StackEvents[]; .LogicalResourceId=="Receipt" and .ResourceStatus=="CREATE_IN_PROGRESS")' ordinary-events.json >/dev/null
# Cross the generic 90-second stabilisation window. The explicit timeout
# still fails, while a provider without a declared timeout is still pending.
sleep 95
for stack in ordinary brief excessive; do
  sdk_call cloudformation describe-stacks --stack-name "$stack" > "$stack-status.json"
  sdk_call cloudformation describe-stack-events --stack-name "$stack" > "$stack-events.json"
done
jq -e '.Stacks[0].StackStatus=="CREATE_IN_PROGRESS"' ordinary-status.json >/dev/null
jq -e '.Stacks[0].StackStatus=="CREATE_FAILED"' brief-status.json >/dev/null
jq -e 'any(.StackEvents[]; .LogicalResourceId=="Receipt" and .ResourceStatus=="CREATE_FAILED"
  and (.ResourceStatusReason|contains("did not receive a response")))' brief-events.json >/dev/null
jq -e 'any(.StackEvents[]; .ResourceStatus=="CREATE_FAILED"
  and (.ResourceStatusReason|contains("ServiceTimeout")))' excessive-events.json >/dev/null
echo "Default callback wait, explicit timeout and out-of-range rejection passed"

# A generated shell block should run in one build session and preserve its status.
builder=$(sdk_call iam create-role --role-name ScalarBuildRunner \
  --assume-role-policy-document '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"},"Action":"sts:AssumeRole"}]}' \
  --query Role.Arn --output text)
for scenario in success failure; do
  if [[ "$scenario" == success ]]; then
    script=$'version: 0.2\nenv:\n  exported-variables: [CHECKED]\nphases:\n  build:\n    commands: |\n      export CHECKED=good\n      test "$CHECKED" = good'
    expected=SUCCEEDED
  else
    script=$'version: 0.2\nphases:\n  build:\n    commands: |\n      echo started\n      exit 7'
    expected=FAILED
  fi
  name="scalar-$scenario"
  sdk_call codebuild create-project --name "$name" \
    --source "$(jq -cn --arg script "$script" '{type:"NO_SOURCE",buildspec:$script}')" \
    --artifacts type=NO_ARTIFACTS \
    --environment type=LINUX_CONTAINER,image=aws/codebuild/standard:7.0,computeType=BUILD_GENERAL1_SMALL \
    --service-role "$builder" >/dev/null
  id=$(sdk_call codebuild start-build --project-name "$name" --query build.id --output text)
  for _ in {1..30}; do
    sdk_call codebuild batch-get-builds --ids "$id" >scalar-result.json
    status=$(jq -er '.builds[0].buildStatus' scalar-result.json)
    [[ "$status" == IN_PROGRESS ]] || break
    sleep 2
  done
  [[ "$status" == "$expected" ]] || { echo "Scalar build $scenario: expected $expected, got $status" >&2; exit 1; }
  if [[ "$scenario" == success ]]; then
    jq -e 'any(.builds[0].exportedEnvironmentVariables[]?; .name=="CHECKED" and .value=="good")' scalar-result.json >/dev/null
  fi
done
echo "CodeBuild scalar shell block: exported value and later failure verified"
