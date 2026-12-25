"""Drive AWS Network Security Manager with boto3 and watch the answers of an API Gateway stage.

The same request to the stage is answered by a Lambda function or blocked by
AWS WAF, depending on which published policy has the highest priority. It needs
the SDK of requirements-newer-models.txt. No AWS account or network is used; the
SDK is held to the loopback origin.
"""
import io
import json
import tempfile
import time
import urllib.error
import urllib.request
import zipfile

from aws_catalog import Team, refused

ACCOUNT = '000000000000'
VISIBILITY = {'SampledRequestsEnabled': False, 'CloudWatchMetricsEnabled': False, 'MetricName': 'nsm'}


def stage(team):
    """A REST API stage whose GET / answers 201 from a Lambda function."""
    iam, functions, api = team.client('iam'), team.client('lambda'), team.client('apigateway')
    role = iam.create_role(RoleName='nsm-target', AssumeRolePolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'Service': 'lambda.amazonaws.com'}}]}))['Role']['Arn']
    code = io.BytesIO()
    with zipfile.ZipFile(code, 'w') as archive:
        archive.writestr('app.py', "def handler(event, context):\n    return {'statusCode': 201, 'body': 'reached'}\n")
    function = functions.create_function(FunctionName='nsm-target', Runtime='python3.12', Role=role, Handler='app.handler',
                                         Code={'ZipFile': code.getvalue()})['FunctionArn']
    rest = api.create_rest_api(name='nsm', endpointConfiguration={'types': ['REGIONAL']})
    root = rest['rootResourceId']
    api.put_method(restApiId=rest['id'], resourceId=root, httpMethod='GET', authorizationType='NONE')
    api.put_integration(restApiId=rest['id'], resourceId=root, httpMethod='GET', type='AWS_PROXY', integrationHttpMethod='POST',
                        uri=f'arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/{function}/invocations')
    functions.add_permission(FunctionName='nsm-target', StatementId='api', Action='lambda:InvokeFunction', Principal='apigateway.amazonaws.com',
                             SourceArn=f'arn:aws:execute-api:us-east-1:{ACCOUNT}:{rest["id"]}/*/GET/')
    api.create_stage(restApiId=rest['id'], stageName='prod', deploymentId=api.create_deployment(restApiId=rest['id'])['id'])
    return rest['id'], f'arn:aws:apigateway:us-east-1::/restapis/{rest["id"]}/stages/prod'


def visit(team, api):
    request = urllib.request.Request(f'{team.endpoint}/_simulator/providers/aws/_execute-api/us-east-1/{api}/prod/',
                                     headers={'X-Simulator-Token': team.token})
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return response.status
    except urllib.error.HTTPError as error:
        return error.code


def policy(nsm, name, priority, rules, resolution='OVERRIDE_ASSOCIATION'):
    return nsm.create_policy(policyName=name, priority=priority, firewallType='WAF', associatedTemplateAndRuleList=rules, policyConfiguration={
        'remediationEnabled': True, 'resourcesCleanUp': True,
        'wafConfig': {'existingCustomerWebACLResolution': resolution, 'conflictResolution': 'MERGE_WHERE_APPLICABLE'}})


def rule(nsm, name, configuration, **more):
    return nsm.create_rule(ruleName=name, firewallType='WAF', ruleType='CONFIGURATION', configuration=configuration, **more)


def deploy(nsm, name, policy_arn, scope_arn):
    return nsm.create_deployment(deploymentName=name, deploymentConfiguration={'enableCrossAccountVisibility': False},
                                 associatedPolicyList=[{'policyIdentifier': policy_arn}], associatedScopeList=[{'scopeIdentifier': scope_arn}])


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_directory:
        team, other = Team(directory), Team(other_directory)
        team.start()
        other.start()
        try:
            nsm, waf = team.client('network-security-manager'), team.client('wafv2')
            api, stage_arn = stage(team)
            assert visit(team, api) == 201

            allow = rule(nsm, 'allow', {'DefaultAction': {'Allow': {}}})['ruleArn']
            block = rule(nsm, 'block', {'DefaultAction': {'Block': {}}}, tags={'team': 'a'})
            visibility = rule(nsm, 'visibility', {'VisibilityConfig': VISIBILITY})['ruleArn']
            baseline_rules = nsm.create_template(templateName='baseline', firewallType='WAF',
                                                 associatedRuleList=[{'ruleIdentifier': allow}, {'ruleIdentifier': visibility}])['templateArn']
            scope = nsm.create_scope(scopeName='stages', scopeConfiguration={'resourceScopes': {'AWS::ApiGateway::Stage': {'includeAll': True}}})['scopeArn']
            baseline = policy(nsm, 'baseline', 20, [{'templateIdentifier': baseline_rules}])['policyArn']
            lockdown = policy(nsm, 'lockdown', 10, [{'ruleIdentifier': block['ruleArn']}])

            # Deployed policies reach the stage; the lower priority number wins.
            first = deploy(nsm, 'baseline', baseline, scope)
            assert first['deploymentCoverage'] == [{'firewallType': 'WAF', 'policyArns': [baseline], 'inScopeResourceTypes': ['AWS::ApiGateway::Stage']}], first
            assert visit(team, api) == 201
            second = deploy(nsm, 'lockdown', lockdown['policyArn'], scope)['deploymentArn']
            assert visit(team, api) == 403
            [made] = waf.list_web_acls(Scope='REGIONAL')['WebACLs']
            assert made['Name'].startswith('NetworkSecurityManager-'), made
            status = {s['deploymentArn']: s for d in (first['deploymentArn'], second)
                      for s in nsm.list_resource_synchronization_statuses(deploymentIdentifier=d)['resourceSynchronizationStatuses']}
            assert status[second]['synchronizationStatus'] == 'IN_SYNC' and status[second]['resourceArn'] == stage_arn, status
            [wrong] = status[first['deploymentArn']]['outOfSyncReasons']['reasons']['WAF']['invalidFirewall']['incorrectSingleValueConfigurations']
            assert wrong == {'configurationName': 'DefaultAction', 'expectedValue': '{"Allow":{}}', 'actualValue': '{"Block":{}}'}, wrong
            [effective] = nsm.list_aggregate_resource_synchronization_statuses()['resourceSynchronizationStatuses']
            assert effective['synchronizationStatus'] == 'IN_SYNC', effective
            assert [c['entityArn'] for c in nsm.list_protected_resource_coverages(resourceArn=stage_arn)['resourceCoverages']] == [lockdown['policyArn'], baseline]

            # A draft changes nothing until it is published.
            draft = nsm.update_policy(policyIdentifier=lockdown['policyArn'], updateToken=lockdown['updateToken'], priority=30, isPublished=False)
            assert draft['status'] == 'DRAFT' and visit(team, api) == 403
            nsm.update_policy(policyIdentifier=lockdown['policyArn'], updateToken=draft['updateToken'], isPublished=True)
            assert visit(team, api) == 201

            # What AWS WAF here can't enforce is refused, and so is a deletion of what is in use.
            refused('ValidationException', lambda: nsm.create_rule(ruleName='geo', firewallType='WAF', ruleType='INSPECTION', configuration={'Name': 'geo'}), 400)
            refused('ValidationException', lambda: nsm.create_scope(scopeName='alb', scopeConfiguration={
                'resourceScopes': {'AWS::ElasticLoadBalancingV2::LoadBalancer::application': {'includeAll': True}}}), 400)
            refused('ConflictException', lambda: nsm.delete_rule(ruleIdentifier=block['ruleArn']), 409)
            refused('ResourceNotFoundException', lambda: nsm.get_rule(ruleIdentifier=allow[:-1] + ('b' if allow[-1] == 'a' else 'a')), 404)
            refused('UnknownOperationException', nsm.list_admin_accounts, 501)

            # A participant may read a rule but not change it.
            team.control('PUT', '/_simulator/v1/iam/principals/auditor/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'network-security-manager:GetRule', 'Resource': allow}]})
            auditor = team.client('network-security-manager', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'auditor'})['AccessToken'])
            assert auditor.get_rule(ruleIdentifier=allow)['configuration'] == {'DefaultAction': {'Allow': {}}}
            refused('AccessDeniedException', lambda: auditor.get_rule(ruleIdentifier=visibility), 403)
            refused('AccessDeniedException', lambda: auditor.delete_deployment(deploymentIdentifier=second), 403)
            assert visit(team, api) == 201

            # Another Region and another team see nothing.
            assert not team.client('network-security-manager', region='ap-northeast-1').list_policies()['policies']
            assert not other.client('network-security-manager').list_policies()['policies']

            # A restart keeps everything, and a web ACL that somebody takes away comes back.
            team.stop()
            team.start()
            nsm, waf = team.client('network-security-manager'), team.client('wafv2')
            assert nsm.list_tags_for_resource(resourceArn=block['ruleArn'])['tags'] == {'team': 'a'}
            nsm.delete_deployment(deploymentIdentifier=first['deploymentArn'])
            [unprotected] = nsm.list_aggregate_resource_synchronization_statuses()['resourceSynchronizationStatuses']
            assert unprotected['remediationIssues']['issues']['WAF']['issueType'] == 'INCOMPLETE_CONFIGURATION', unprotected
            assert visit(team, api) == 201 and not waf.list_web_acls(Scope='REGIONAL')['WebACLs']
            current = nsm.get_policy(policyIdentifier=lockdown['policyArn'])
            nsm.update_policy(policyIdentifier=lockdown['policyArn'], updateToken=current['updateToken'], isPublished=True,
                              associatedTemplateAndRuleList=[{'ruleIdentifier': block['ruleArn']}, {'ruleIdentifier': visibility}])
            assert visit(team, api) == 403
            waf.disassociate_web_acl(ResourceArn=stage_arn)
            deadline = time.monotonic() + 15
            while visit(team, api) != 403:
                assert time.monotonic() < deadline, 'the stage stayed unprotected'
                time.sleep(0.2)

            # Nothing is left after the deletion, and a deployment keeps no API from being deleted.
            nsm.delete_deployment(deploymentIdentifier=second)
            assert visit(team, api) == 201 and not waf.list_web_acls(Scope='REGIONAL')['WebACLs']
            second = deploy(nsm, 'again', lockdown['policyArn'], scope)['deploymentArn']
            assert visit(team, api) == 403
            team.client('apigateway').delete_rest_api(restApiId=api)
            assert not nsm.list_aggregate_resource_synchronization_statuses()['resourceSynchronizationStatuses']
            assert not waf.list_web_acls(Scope='REGIONAL')['WebACLs']
            nsm.delete_deployment(deploymentIdentifier=second)
            for arn in (baseline, lockdown['policyArn']):
                nsm.delete_policy(policyIdentifier=arn)
            nsm.delete_template(templateIdentifier=baseline_rules)
            nsm.delete_scope(scopeIdentifier=scope)
            for arn in (allow, block['ruleArn'], visibility):
                nsm.delete_rule(ruleIdentifier=arn)
            assert not nsm.list_rules()['rules']
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Network Security Manager policies decided the answers of an API Gateway stage through AWS WAF: priority, drafts, '
          'refusals, participant IAM, Region and team isolation, restart, repair and cleanup passed.')


if __name__ == '__main__':
    main()
