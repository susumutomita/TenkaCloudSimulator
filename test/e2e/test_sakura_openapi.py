"""Static Sakura schema/examples and exact existing reference preservation.

Uses existing Draft202012Validator locally; no HTTP/server, SDK, browser or
full OpenAPI-validator claim. Native parser lexical constraints are separate.
"""
import copy
import hashlib
import json
from pathlib import Path
import unittest

from jsonschema import ValidationError
from openapi_json10 import validator
from kms_reference_projection import project_before_kms_grants_and_deletion
from route53_openapi import project_before_route53, project_before_route53_console, project_before_storage_clients
from cloudwatch_reference_projection import project_monitoring
from iam_key_reference_projection import project_iam_key_metadata
from s3_default_storage_reference_projection import project_before_s3_default_storage_class
from route53_ptr_reference import project_before_ptr
from batch_reference_projection import project_batches
from secret_reference_projection import project_secret_description
from ssm_document_reference import project_before_ssm_document_versions

ROOT = Path(__file__).resolve().parents[2]
COLLECTION = '/_simulator/providers/sakura/cloud/zone/{zone}/api/cloud/1.1/disk'
ITEM = COLLECTION + '/{diskId}'
NEW_IDS = {'SakuraListDisks','SakuraCreateDisk','SakuraGetDisk','SakuraUpdateDisk','SakuraDeleteDisk'}
MULTIPART_IDS = {'S3MultipartUpload'}
OLD_IDS = {'AddPermission', 'AzureCreateContainer', 'AzureDeleteBlob', 'AzureDeleteContainer', 'AzureGetBlob', 'AzureGetBlobProperties', 'AzureGetContainerProperties', 'AzureListBlobs', 'AzureListContainers', 'AzurePutBlob', 'Capabilities', 'CreateBucket', 'CreateDeployment', 'CreateFunction', 'CreateResource', 'CreateRestApi', 'CreateStage', 'DeleteBucket', 'DeleteFunction', 'DeleteIdentityPolicy', 'DeleteObject', 'DeleteResource', 'DeleteRestApi', 'DeleteStage', 'GCPCreateBucket', 'GCPDeleteBucket', 'GCPDeleteObject', 'GCPDownloadObject', 'GCPGetBucket', 'GCPGetObject', 'GCPListBuckets', 'GCPListObjects', 'GCPUploadObject', 'GetDeployment', 'GetFunctionConfiguration', 'GetIdentityPolicy', 'GetMethod', 'GetObject', 'GetPolicy', 'GetResource', 'GetResources', 'GetRestApi', 'GetRestApis', 'GetStage', 'HeadBucket', 'HeadObject', 'IAMRoleQueryOperation', 'Invoke', 'InvokeLocalRESTProxyGet', 'InvokeLocalRESTProxyPost', 'ListBuckets', 'ListFunctions', 'ListObjectsV2OrGetBucketLocation', 'ListPrincipals', 'PutIdentityPolicy', 'PutIntegration', 'PutMethod', 'PutObject', 'RemovePermission', 'UpdateFunctionCode', 'awsRegionalOperation'}
METHODS = {'get','post','put','delete','head','patch','options'}
JSON11 = 'application/x-amz-json-1.1'


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()).hexdigest()


def operations(spec):
    return [(path,method,value) for path,item in spec['paths'].items() for method,value in item.items() if method in METHODS]



def project_elbv2_query_examples(spec):
    """Remove the thirteen reviewed ELBv2 templates before checking the inherited API."""
    post = spec['paths']['/']['post']
    form = post['requestBody']['content']['application/x-www-form-urlencoded']
    props = form['schema']['properties']
    actions = ('CreateLoadBalancer', 'DescribeLoadBalancers', 'DeleteLoadBalancer',
               'CreateTargetGroup', 'DescribeTargetGroups', 'ModifyTargetGroup', 'DeleteTargetGroup',
               'RegisterTargets', 'DeregisterTargets', 'DescribeTargetHealth',
               'CreateListener', 'DescribeListeners', 'DeleteListener')
    enum = props['Action']['enum']
    assert tuple(enum[-len(actions):]) == actions and all(enum.count(action) == 1 for action in actions)
    del enum[-len(actions):]
    services = next(p['schema']['enum'] for p in post['parameters'] if p.get('name') == 'X-Simulator-Service')
    for values, added in ((services, 'elasticloadbalancing'), (props['Version']['enum'], '2015-12-01')):
        assert values.count(added) == 1 and values[-1] == added
        values.pop()
    examples = {action: form['examples'].pop(action, None) for action in actions}
    assert digest(examples) == 'cf8ce99242075bf67a4e3fd472baf4807f3fc0b08a8e15f2ee05449a65785bd6'
    added_fields = ('Name', 'Subnets.member.1', 'Subnets.member.2', 'SecurityGroups.member.1',
                    'Names.member.1', 'PageSize', 'LoadBalancerArns.member.1', 'LoadBalancerArn',
                    'TargetType', 'TargetGroupArn', 'HealthCheckEnabled', 'HealthCheckPath',
                    'Targets.member.1.Id', 'Protocol', 'Port', 'DefaultActions.member.1.Type',
                    'DefaultActions.member.1.TargetGroupArn', 'ListenerArn')
    fields = {key: props.pop(key, None) for key in added_fields}
    assert digest(fields) == '7fcd469f0ea13612a2bd707f0c924c75831e330aa7732ab7854f8e440bea93f9'


def project_simpledb_write_cleanup(spec):
    """Remove only the exact two additive practice examples and optional fields."""
    project_elbv2_query_examples(spec)
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    props = form['schema']['properties']
    actions = props['Action']['enum']
    assert actions[-2:] == ['PutAttributes', 'DeleteDomain'], 'SimpleDB write actions changed'
    assert all(actions.count(a) == 1 for a in actions[-2:]), 'SimpleDB write actions duplicated'
    del actions[-2:]
    assert next(iter(form['examples'])) == 'DescribeStacks', 'Default Query example changed'
    examples = {k: form['examples'].pop(k, None) for k in ('PutAttributes', 'DeleteDomain')}
    assert digest(examples) == '90a08915badff0c9cdef93abc0e81ec9fceb8509f518c4398e67fc7893b61f9f', 'SimpleDB write presets changed'
    fields = {k: props.pop(k, None) for k in ('Attribute.1.Name', 'Attribute.1.Value', 'Attribute.1.Replace')}
    assert digest(fields) == 'bb4261ea7d0fe27a84acff96ce4b4dd8b6936318b921012a6c0f199e53b20b1a', 'SimpleDB write fields changed'


def project_simpledb_create_domain(spec):
    """Undo only the bounded CreateDomain preset before the historical guards."""
    project_simpledb_write_cleanup(spec)
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    fields = form['schema']['properties']
    actions = fields['Action']['enum']
    assert actions.count('CreateDomain') == 1 and actions[-1] == 'CreateDomain', 'SimpleDB CreateDomain action changed'
    actions.pop()
    examples = form['examples']
    assert next(iter(examples)) == 'DescribeStacks', 'Default Query example changed'
    assert digest(examples.pop('CreateDomain', None)) == 'd6a8cee60d5cdb13ff54982c39ba0da3d68c6b9023daf96c2f6492b5eb64bdb6', 'SimpleDB CreateDomain preset changed'
    domain = fields.get('DomainName', {})
    assert domain.get('description') == 'For CreateDomain, choose a disposable local domain name. For DomainMetadata, GetAttributes or DeleteAttributes, use an existing local domain. Do not include DomainName for Select; use the domain in SelectExpression.', 'SimpleDB CreateDomain DomainName note changed'
    domain['description'] = 'Existing local domain for DomainMetadata, GetAttributes or DeleteAttributes. Do not include DomainName for Select; use the domain in SelectExpression.'


def project_ec2_network_reads(spec):
    """Validate merged EC2 additions before the older exact reference guards."""
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    actions = form['schema']['properties']['Action']['enum']
    assert actions[-2:] == ['DescribeInternetGateways', 'DescribeRouteTables'], 'EC2 network actions changed'
    assert all(actions.count(a) == 1 for a in actions[-2:]), 'EC2 network actions duplicated'
    del actions[-2:]
    examples = {k: form['examples'].pop(k, None) for k in ('DescribeInternetGateways', 'DescribeRouteTables')}
    assert digest(examples) == '8400e431ce9b8cfa6f51e2580b7c2e87adc1939a20f8eba2722f63bd490c33e2', 'EC2 network presets changed'
    fields = {k: form['schema']['properties'].pop(k, None) for k in ('MaxResults', 'NextToken', 'RouteTableId.1')}
    assert digest(fields) == '16f740c0ef9bf36df542b00b41622fead2864cc421133ce1967202ececd57f0e', 'EC2 network fields changed'
    form['schema']['properties']['NextToken'] = {'type': 'string', 'description': 'Omit on the first page. For Select, copy the token from the previous XML result without changing the expression or ConsistentRead.'}


def project_ec2_describe_instances(spec):
    """Undo exactly the one EC2 Query preset, leaving all inherited defaults intact."""
    project_ec2_network_reads(spec)
    post = spec['paths']['/']['post']
    service, = (p for p in post['parameters'] if p.get('name') == 'X-Simulator-Service')
    form = post['requestBody']['content']['application/x-www-form-urlencoded']
    fields = form['schema']['properties']
    for choices, value in ((service['schema']['enum'], 'ec2'),
                           (fields['Action']['enum'], 'DescribeInstances'),
                           (fields['Version']['enum'], '2016-11-15')):
        assert choices.count(value) == 1 and choices[-1] == value, 'EC2 option changed: ' + value
        choices.pop()
    examples = form['examples']
    assert next(iter(examples)) == 'DescribeStacks', 'Default Query example changed'
    assert digest(examples.pop('DescribeInstances', None)) == '98e0dc514c8397bec15a2535638fc0a14778a98a42c97aa09b85e0d2950fa674', 'EC2 DescribeInstances preset changed'


def project_simpledb_get_attributes(spec):
    """Undo only the reviewed GetAttributes preset and its shared field notes."""
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    props = form['schema']['properties']
    actions = props['Action']['enum']
    assert actions.count('GetAttributes') == 1 and actions[-1] == 'GetAttributes', 'SimpleDB GetAttributes action changed'
    actions.pop()
    assert next(iter(form['examples'])) == 'DescribeStacks', 'Existing root POST default example changed'
    assert digest(form['examples'].pop('GetAttributes', None)) == '7d9e2594400ac49720ee8792e67549ebb027ac64aa5cb1489c389e0d6abe01fd', 'SimpleDB GetAttributes preset changed'
    assert digest(props.pop('ItemName', None)) == '4f3ce58d185af32421e5714428e0a11cebb1124e92add7445387ca04d831f516', 'SimpleDB ItemName field changed'
    domain = props.get('DomainName', {})
    assert domain.get('description') == 'Existing local domain for DomainMetadata, GetAttributes or DeleteAttributes. Do not include DomainName for Select; use the domain in SelectExpression.', 'SimpleDB GetAttributes domain note changed'
    domain['description'] = 'Existing local domain for DomainMetadata or DeleteAttributes. Do not include DomainName for Select; use the domain in SelectExpression.'
    consistent = props.get('ConsistentRead', {})
    assert consistent.get('description') == 'Optional for GetAttributes or Select. Keep the same value on every Select page.', 'SimpleDB GetAttributes consistency note changed'
    consistent['description'] = 'Optional for Select. Keep the same value on every page.'


def project_simpledb_select(spec):
    """Project only the precise reviewed additions, preserving all earlier guards."""
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    props = form['schema']['properties']
    actions = props['Action']['enum']
    # DeleteAttributes previously had a template but was missing from the enum.
    assert actions[-2:] == ['DeleteAttributes', 'Select'] and all(actions.count(a) == 1 for a in actions[-2:]), 'SimpleDB Select action list changed'
    del actions[-2:]
    fields = {k: props.pop(k, None) for k in ('SelectExpression', 'ConsistentRead', 'NextToken')}
    assert digest(fields) == '1f253a796e2b3f502a9bfd70be5f1c0140ea8cd974db9646497a7a743401111a', 'SimpleDB Select fields changed'
    assert digest(form['examples'].pop('Select', None)) == '2d5602fc395a166ae8ded1f65fb99b43e0aaee42ec97751cceb224e565d62c2c', 'SimpleDB Select example changed'
    domain = props.get('DomainName', {})
    assert domain.get('description') == 'Existing local domain for DomainMetadata or DeleteAttributes. Do not include DomainName for Select; use the domain in SelectExpression.', 'SimpleDB domain documentation changed'
    domain['description'] = 'Existing local SimpleDB domain name, required for DomainMetadata only in these presets.'


def project_simpledb_domain_metadata(spec):
    """Validate and remove the exact additive read-only metadata preset."""
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    props = form['schema']['properties']
    actions = props['Action']['enum']
    assert actions.count('DomainMetadata') == 1 and actions[-1] == 'DomainMetadata', 'SimpleDB metadata action changed'
    actions.pop()
    assert digest(props.pop('DomainName', None)) == 'd83344e74f00a68db4243541dc1c653b379c0dfcc964f9c6d932fc72a69bfe44', 'SimpleDB metadata domain input changed'
    assert digest(form['examples'].pop('DomainMetadata', None)) == 'd5fbab8045e59efb874fa56f007e41554cbc01660f44b57f34bc7e3637191c69', 'SimpleDB metadata example changed'


def project_simpledb_list_domains(spec):
    """Validate then remove only the reviewed root POST reference additions."""
    post = spec['paths']['/']['post']
    services = [p for p in post['parameters'] if p.get('name') == 'X-Simulator-Service']
    assert len(services) == 1, 'SimpleDB service selector changed'
    form = post['requestBody']['content']['application/x-www-form-urlencoded']
    props = form['schema']['properties']
    for values, choice in ((services[0]['schema']['enum'], 'sdb'),
                           (props['Action']['enum'], 'ListDomains'),
                           (props['Version']['enum'], '2009-04-15')):
        assert values.count(choice) == 1 and values[-1] == choice, 'SimpleDB option changed: ' + choice
        values.pop()
    example = form['examples'].pop('ListDomains', None)
    assert digest(example) == '46fb6adf3e85a3be1ce01bfb2aedf045387aae365b8715f1fe7b127d1ee536ef', 'SimpleDB ListDomains example changed'
    response = post['responses']['200']['content'].pop('text/xml', None)
    assert digest(response) == '11a7932f16b348011034c0f82be5a858922db9d92fcec924d3190612c5c6bc09', 'SimpleDB XML media/example changed'



def project_simpledb_delete_attributes(spec):
    """Validate the exact conditional single-value XML Query preset."""
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    example = form['examples'].pop('DeleteAttributes', None)
    assert digest(example) == '155821983ff943031d61913b8d87b4a4bf6ea735567231b1fb51bfff69e18536', 'SimpleDB DeleteAttributes preset changed'


SERVER_COLLECTION = '/_simulator/providers/sakura/cloud/zone/{zone}/api/cloud/1.1/server'


def project_before_sakura_connections(spec):
    """Check and remove only the reviewed labels, Server connection and search of the Sakura Disks."""
    for path in (COLLECTION, ITEM):
        for method in METHODS & set(spec['paths'].get(path, ())):
            operation = spec['paths'][path][method]
            if method == 'delete':
                assert digest(operation['responses'].pop('409', None)) == 'dafd13e0172e4995644b1a1476d4b943b9fadb6398ef634a63159a65928082c4', 'Refusal of a connected Disk changed'
            text = operation['description'].replace(' With Include or Exclude, a Disk has only the chosen members, not every required member of the schema.', '')
            assert text.count('billing, copies/resize') == 1, 'Disk reference text changed'
            operation['description'] = text.replace('billing, copies/resize', 'billing, server attachment, copies/resize').replace(
                'The same object accepts Filter, Sort, Include and Exclude; see docs/sakura.md for their keys and limits.', 'No Filter/Sort parameters.')
    schemas = spec['components']['schemas']
    window = schemas['SakuraDiskListWindow']
    assert digest(window) == 'f3fc31101478ff8abbe918a4a00745490671bd512d8b95a6c842ae64047217c0', 'Disk search keys changed'
    for key in ('Filter', 'Sort', 'Include', 'Exclude'):
        del window['properties'][key]
    window['properties']['Count']['maximum'] = 100
    window['description'] = window['description'].replace('means all the remaining rows, at most100.', 'means remaining up to100.')
    names = ('Tags', 'Icon', 'Server')
    disk = schemas['SakuraDisk']['properties']
    assert digest({name: disk.pop(name, None) for name in names}) == 'd09dd82f0d5c6e45e35c419983ae415148f595a46e08983c0c4463dc6b27d6cb', 'Disk labels or connection changed'
    for request, expected in (('SakuraCreateDiskRequest', '18330bb7fe61424e6971493f4b4ffeaa08fb00fa537de78055f8406f59f4f1ac'),
                              ('SakuraUpdateDiskRequest', '846ad532544638360f26aa85c2738b0f39e1a92c8e64db037c8a9f9c438a9065')):
        fields = schemas[request]['properties']['Disk']['properties']
        assert digest({name: fields.pop(name, None) for name in names}) == expected, request + ' labels or connection changed'
        fields['Tags'] = {'anyOf': [{'type': 'array', 'maxItems': 0, 'items': False}, {'type': 'null'}]}
        fields['Icon'] = {'$ref': '#/components/schemas/SakuraNeutralIcon'}


def project_sakura_server_list_only(spec):
    """Check and remove only the reviewed Sakura Server list path and tag."""
    spec = copy.deepcopy(spec)
    project_before_sakura_connections(spec)
    tag = {'name': 'Sakura Server metadata',
           'description': 'Read saved Server metadata and its saved connections to interfaces and Disks in the configured local zone; no VM runs.'}
    declared = [entry for entry in spec['tags'] if entry['name'] == tag['name']]
    grouped = [group for group in spec['x-tagGroups'] if tag['name'] in group['tags']]
    assert declared == [tag], 'Server List tag missing or changed'
    assert len(grouped) == 1 and grouped[0]['name'] == 'Sakura Cloud', 'Server List tag misgrouped'
    assert grouped[0]['tags'].count(tag['name']) == 1, 'Server List tag duplicated'
    spec['tags'].remove(tag)
    grouped[0]['tags'].remove(tag['name'])
    server = spec['paths'].pop(SERVER_COLLECTION, None)
    assert digest(server) == '9957ce56e95c08504e6d2139faf08eaea159ef0970fd2b6635fa8f3667c9c737', 'Server List reference changed'
    return spec


def project_before_redrive_policy_and_template_url(spec):
    """Check and remove the dead-letter queue attribute of SQS and the TemplateURL of CreateStack."""
    schemas = spec['components']['schemas']
    policy = schemas['SQSQueueConfiguration']['properties'].pop('RedrivePolicy', None)
    assert digest(policy) == 'a3594569a428bc147449f4d3e72eeca8de44a0e31b042611075069c27552cb2f', 'SQS RedrivePolicy reference changed'
    names = schemas['SQSGetQueueAttributesRequest']['properties']['AttributeNames']['items']['enum']
    assert names.count('RedrivePolicy') == 1, 'SQS RedrivePolicy attribute name changed'
    names.remove('RedrivePolicy')
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']['schema']['properties']
    assert digest(form.pop('TemplateURL', None)) == 'a07ee3c5eb3a2b48e4af05c776ea132dc856de1e26bc9f93a75f069e831cfc36', 'CreateStack TemplateURL reference changed'


# Reverse the OpenAPI edits since b8c89141. Each pin covers one complete
# addition or the exact current and former text. Leave all inherited fields
# in place for the historical document checks.
_ROOT = ('paths', '/', 'post', 'requestBody', 'content')
_FORM = _ROOT + ('application/x-www-form-urlencoded',)
_ACTIONS = _FORM + ('schema', 'properties', 'Action', 'enum')
_NATIVE = ('paths', '/_simulator/providers/aws/', 'post', 'requestBody', 'content',
           'application/x-www-form-urlencoded')
_LOGS = _ROOT + ('application/x-amz-json-1.1',)
_BUCKET = ('paths', '/{bucket}')
_XML = _BUCKET + ('put', 'requestBody', 'content', 'application/xml')
_FUNCTION = ('paths', '/2015-03-31/functions', 'post', 'requestBody', 'content',
             'application/json', 'schema', 'properties')
_SCHEMAS = ('components', 'schemas')
_POLICY = '/2015-03-31/functions/{FunctionName}/policy'
_URL_TEXT = (
    'a function has no arbitrary network or HTTP access. A function URL answers at '
    '`/_lambda-url/{region}/{url-id}/{path}`.',
    'arbitrary network/HTTP and Function URLs remain unsupported.',
)
_GRANT_TEXT = (
    'The native API also accepts the grants of a public function URL and of other local services; '
    'this form does not. No cross-account grants or qualifiers.',
    'No public/cross-account grants, qualifiers, Function URLs or other service principals.',
)

# 72ef733d Lambda Function URLs
# (path, accepted digest, replacement phrase pair, preceding digest)
_AWS_DESCRIPTIONS = (
    (('info', 'description'),
     'c065f544429eb5dfbeb4e3bb0f909f2a212300843ee2e34b5e8cd33c7cb6c3fb', _URL_TEXT,
     '10963b3fb91d81e395737055842e3fa9e2ca26dc1540262f119a3d04f5a48f72'),
    (('paths', _POLICY, 'post', 'description'),
     'dbf020076dd2b2e07ca9020a21d05aa4eaeb5f553857712075766f561bef0a2c', _GRANT_TEXT,
     '9c5610f0bc1ddb1dd1617474f6cd8345ae473b88c5407a3a8747ff3badbafa5f'),
    (('paths', _POLICY, 'get', 'description'),
     'dad4559958bc86dd8c3b7b630cf5636fd19721b2e4f69aed2ceffdaa54d68913', _GRANT_TEXT,
     '57be85f56e1a6ecb0025438394960f41def14601318b0855a9b0cec4eda20eaf'),
    (('paths', _POLICY + '/{StatementId}', 'delete', 'description'),
     'f8ad145081e9ef776f1dc64ff75f224d828c892c72ce86070105ae267ebcc3fe', _GRANT_TEXT,
     '3b13a9b8b2c4157eccf6132758e911568b84f372ac5431850bb54f767867461f'),
)
# 3e706c12 also raised the maximum function timeout from 30 to 60.
_AWS_TIMEOUT = _FUNCTION + ('Timeout', 'maximum')

_AWS_ADDITIONS = (
    # ace358d5 IAM permissions boundaries
    (_ACTIONS + (12,),
     '0fd9847986f933b63aa7f5306acc7e15a14d30c0e0ca04a486c1a86ba13b5d26'),
    (_ACTIONS + (13,),
     'd0babdf66caf0b6de2ab4488b8a40df8c1233c98ef9c3099404286db4971beae'),
    (_FORM + ('examples', 'PutRolePermissionsBoundary'),
     '0c2894ec4433ca36a19e8cf9958c8679a060b0312f71e32f7e6ddbc41d913a07'),
    (_FORM + ('examples', 'DeleteRolePermissionsBoundary'),
     '53a7628023ab6365aa2de4bcb0edcb16bbbad2b36e0b9bd5efed15170d693973'),
    (_NATIVE + ('schema', 'oneOf', 0, 'properties', 'PermissionsBoundary'),
     '69efd41d8b39e53b4aa699b2a767da49366128d59643ec0f2572708b2b0d9734'),
    (_NATIVE + ('schema', 'oneOf', 8),
     '9716108d44a3180dcbe0bfb2ea60bf4339ce6a026fb33290a182528335de86a2'),
    (_NATIVE + ('schema', 'oneOf', 9),
     '1374276975bdb9f3bee89cdaed1eae2578664a50e6711bcc1a215e30565639b1'),
    (_NATIVE + ('examples', 'PutRolePermissionsBoundary'),
     '0c2894ec4433ca36a19e8cf9958c8679a060b0312f71e32f7e6ddbc41d913a07'),
    (_NATIVE + ('examples', 'DeleteRolePermissionsBoundary'),
     '53a7628023ab6365aa2de4bcb0edcb16bbbad2b36e0b9bd5efed15170d693973'),
    # a6367f2e ELBv2 tags
    (_ACTIONS + (45,),
     '9178ca11470f5d665856bd60a2afc27ab22a13439a29abe6e6a8649a0805cb5e'),
    (_ACTIONS + (46,),
     '92bf8db3bd393755cd97d834ab46cef8a0cfb89f15a1382d673be362202ddce1'),
    (_ACTIONS + (47,),
     'b5585f9b59796c78930ea5aa403035406799f166a6ddc1dd2721ec428894d73e'),
    (_FORM + ('examples', 'DescribeTags'),
     '420c53460a24890f7173add1688d03eeb692df366bf4cb2539b241d00759658b'),
    (_FORM + ('examples', 'AddTags'),
     'cd3eb692d1083210551f4eb4990b92de1456217ce2c1a64a3a29f26638553ed5'),
    (_FORM + ('examples', 'RemoveTags'),
     '861d736883d5ff00e73350adb67ae1c0e1eeeb5fa9bf192eedd38ed335de7a29'),
    # 3e706c12 log retention, S3 lifecycle and Lambda logging
    (_LOGS + ('schema', 'anyOf', 10),
     '384d07270c6922606ee683454e2802b8e138fe997d32dca29749c097db349845'),
    (_LOGS + ('schema', 'anyOf', 11),
     '0467f5ed45fb1d0c9519015f5ae8f33ca6e971c55fd9e954dc7989abb2f7176a'),
    (_LOGS + ('examples', 'LogsPutRetentionPolicy'),
     '627ae6e2df93962d26644dedf8d6f57db237912cc0c7121f108eead727c825f3'),
    (_LOGS + ('examples', 'LogsDeleteRetentionPolicy'),
     '7d8d1d404f92ff8c2b0d622bbb674071523d3b5bc0c4492d8cf8410af9010e4d'),
    (_BUCKET + ('put', 'parameters', 7),
     'e5421530c041a097f812c94692c52bdd2ccb7609e5a602f6074e5a44067214b5'),
    (_XML + ('schema', 'oneOf', 5),
     'bb32b627b4b21b5db958a116b39bc05b1d49d1ab51e37566e7a9d32180d9b9f6'),
    (_XML + ('examples', 'lifecycle'),
     'c6b9c491b5462826ceec83c140ec3e3f1688602f0524dfc4d1acc48ef341644e'),
    (_BUCKET + ('get', 'parameters', 22),
     '057f151017c4981b257bb7d358b0b855aa2e38061e01320ca3c3480b8a821bd4'),
    (_BUCKET + ('delete', 'parameters', 4),
     '9c2a68e3c3907e25c4ea8427f047d256b24441014b31c6ca38548ff276555a1d'),
    (_FUNCTION + ('LoggingConfig',),
     '9b11eeeefedf6466dd6ccfd342b2c6753f8825c710a6972124f47abc1dd0660c'),
    (_SCHEMAS + ('LogsPutRetentionPolicyRequest',),
     '90461654f1e2bab6878f1c039c05a541e88d633b439cc44dd14f17e51e0d34a3'),
    (_SCHEMAS + ('LogsDeleteRetentionPolicyRequest',),
     '6967779fcc9e7800b05b8768db360715a48178b05a932c19d95374ca3032c227'),
    (_SCHEMAS + ('LogsRejectedLogEventsInfo', 'properties', 'expiredLogEventEndIndex'),
     '0d3ac1e9e006c0119b57d0512759bd7e261ea0d8cb38951a5183d17cdb4391f0'),
    (_SCHEMAS + ('S3LifecycleConfiguration',),
     'b29ee627fc6e6a75d42181ad75c5b4f2f6ab2c6664f2d353ce811b9b330ee9d3'),
)


def _aws_field(spec, path):
    parent = spec
    try:
        for key in path[:-1]:
            parent = parent[key]
        return parent, path[-1], parent[path[-1]]
    except (IndexError, KeyError, TypeError):
        raise AssertionError(f'AWS reference field missing: {path}') from None


def project_before_function_urls(spec):
    """Check all four layers before changing any field of this private copy."""
    pending = []
    for path, accepted, (phrase, prior), preceding in _AWS_DESCRIPTIONS:
        parent, key, value = _aws_field(spec, path)
        assert digest(value) == accepted and value.count(phrase) == 1, path
        restored = value.replace(phrase, prior)
        assert digest(restored) == preceding, path
        pending.append((parent, key, restored))

    parent, key, timeout = _aws_field(spec, _AWS_TIMEOUT)
    assert type(timeout) is int and timeout == 60, _AWS_TIMEOUT
    pending.append((parent, key, 30))

    # Dict order determines which examples the console offers first.
    for media, anchor, additions in (
        (_FORM, 'AttachRolePolicy', ['PutRolePermissionsBoundary', 'DeleteRolePermissionsBoundary']),
        (_NATIVE, 'AttachRolePolicy', ['PutRolePermissionsBoundary', 'DeleteRolePermissionsBoundary']),
        (_FORM, 'DeleteListener', ['DescribeTags', 'AddTags', 'RemoveTags']),
        (_LOGS, 'LogsDeleteLogGroup', ['LogsPutRetentionPolicy', 'LogsDeleteRetentionPolicy']),
        (_XML, 'defaultStorageClass', ['lifecycle']),
    ):
        examples = list(_aws_field(spec, media + ('examples',))[2])
        assert anchor in examples, anchor
        start = examples.index(anchor) + 1
        assert examples[start:start + len(additions)] == additions, additions

    removals = []
    for path, accepted in _AWS_ADDITIONS:
        parent, key, value = _aws_field(spec, path)
        assert digest(value) == accepted, f'AWS reference field changed: {path}'
        if isinstance(key, int):
            if isinstance(value, dict):
                marker, = value.keys() & {'name', 'title', '$ref'}
                assert sum(isinstance(item, dict) and item.get(marker) == value[marker]
                           for item in parent) == 1, path
            else:
                assert parent.count(value) == 1, path
        removals.append((parent, key))

    for parent, key, restored in pending:
        parent[key] = restored
    # Entries within each array are recorded in ascending order.
    for parent, key in reversed(removals):
        del parent[key]


def project_server_list(spec):
    spec = project_sakura_server_list_only(spec)
    project_before_function_urls(spec)
    project_before_redrive_policy_and_template_url(spec)
    project_iam_key_metadata(spec)
    project_before_s3_default_storage_class(spec, digest)
    project_before_kms_grants_and_deletion(spec, digest)
    project_monitoring(spec)
    project_simpledb_create_domain(spec)
    project_ec2_describe_instances(spec)
    project_simpledb_delete_attributes(spec)
    project_simpledb_get_attributes(spec)
    project_simpledb_select(spec)
    project_simpledb_domain_metadata(spec)
    project_simpledb_list_domains(spec)
    inherited = copy.deepcopy(spec)
    project_before_route53_console(inherited)
    project_before_ptr(inherited['paths'])
    project_before_storage_clients(inherited)
    # The older Sakura guard already covered the preceding SSM API. The
    # full SSM projection later still sees and validates all seven operations.
    project_before_ssm_document_versions(inherited)
    assert digest(inherited['paths']) == '1dce93acc032ee7c312d7a8bd9e7442368953b59403f494e5fb3ab8e20d2ede8', 'Pre-existing reference paths changed'
    assert digest(inherited) == '62dc82bc8496d80e92364df28c940012d22498553e779929dd10fa431a0a57c6', 'Pre-existing reference spec changed'
    return spec


def preserved(spec):
    spec = project_server_list(spec)
    spec = project_before_route53(spec)
    # Validate the three reviewed DeleteLogStream additions exactly, then remove
    # only those additions from a copy. Every pre-existing digest below is kept
    # unchanged. This projection was checked against public main36e72c4 in full.
    spec = copy.deepcopy(spec)
    project_secret_description(spec)
    project_batches(spec)
    media = spec['paths']['/']['post']['requestBody']['content'][JSON11]
    assert len(media['examples']) == 29
    example = media['examples'].pop('LogsDeleteLogStream', None)
    assert digest(example) == '4cdfa75bc2b88d7b001a0ac6b79335cbf71f149bcfc119d35f17dd9b2612ac9d', 'DeleteLogStream example changed'
    schema = spec['components']['schemas'].pop('LogsDeleteLogStreamRequest', None)
    assert digest(schema) == '6f9dfb1a9f99ef42ef8438e1d16f2460734216168877c7fe7792c416aa93d736', 'DeleteLogStream schema changed'
    ref = {'$ref': '#/components/schemas/LogsDeleteLogStreamRequest'}
    union = media['schema']['anyOf']
    assert union.count(ref) == 1 and union[-1] == ref, 'DeleteLogStream union binding changed'
    union.pop()
    # Exact main d166f56 projections plus reviewed bounded S3 multipart queries,
    # descriptions, regional/auth headers and object POST, then the seven native
    # IAM profile examples/action fields at root and the AWS alias. The reviewed
    # profile and pinned SSM builtin additions change only IAM descriptions and
    # PolicyArn fields. Lambda Tail changes only Invoke description/request/response
    # headers. All other paths and components stay exact.
    # The independent paths digest excludes only the two existing Sakura paths.
    original_paths = {path:value for path,value in spec['paths'].items() if path not in (COLLECTION,ITEM)}
    assert len(original_paths)==34
    assert digest(original_paths)=='378c3fd3366f4b824a0f74e613e45edf1663eda1d4281134e3f3fe03732676b0', 'Existing paths/operations/response examples changed'
    original = copy.deepcopy(spec['components'])
    original.pop('securitySchemes',None)
    for group in ('schemas','parameters'):
        original[group]={name:value for name,value in original[group].items() if not name.startswith('Sakura')}
    assert digest(original)=='666030651aa243e81d3c3a5e376473f2ec48725dfc4962fd563dbb1f3bb0998d', 'Existing components changed'
    media=spec['paths']['/']['post']['requestBody']['content'][JSON11]
    assert len(media['examples'])==28
    assert digest(media)=='b96fff5512a8e196907d650263e61c839c1275ca2ea4415991361021852d13a2', 'Shared JSON1.1 schema/templates changed'
    ids=[op['operationId'] for _,_,op in operations(spec)]
    assert len(ids)==67 and len(set(ids))==67 and set(ids)==OLD_IDS|NEW_IDS|MULTIPART_IDS


def native_shape(spec):
    assert {m for m in spec['paths'][COLLECTION] if m in METHODS}=={'get','post'}
    assert {m for m in spec['paths'][ITEM] if m in METHODS}=={'get','put','delete'}
    expected={'ID','Name','Description','SizeMB','Plan','Connection','CreatedAt','ModifiedAt'}
    disk=spec['components']['schemas']['SakuraDisk']
    assert set(disk['properties'])==expected|{'Tags','Icon','Server'} and set(disk['required'])==expected
    assert disk['additionalProperties'] is False
    assert disk['properties']['SizeMB']['const']==20480
    assert disk['properties']['Plan']['properties']['ID']['const']==4
    assert disk['properties']['Connection']['const']=='virtio'
    for path,method,op in operations(spec):
        if op['operationId'] not in NEW_IDS: continue
        assert op['tags']==['Sakura Disk configuration']
        assert op['security']==[{'SakuraDummyProtocolMarker':[]}]
        refs=[p.get('$ref') for p in op['parameters']]
        assert len(refs)==len(set(refs)) and '#/components/parameters/SimulatorToken' in refs
        assert '#/components/parameters/SakuraExerciseIdentity' in refs
        assert not any(p.get('in')=='query' for p in op['parameters'])
        if method in ('get','delete'): assert 'requestBody' not in op
        assert 'disabled by default' in op['description']
        assert '404' in op['responses'] and 'text/plain' in op['responses']['404']['content']
        assert op['responses']['404']['content']['text/plain']['example']=='Provider not implemented\n'
    query=spec['paths'][COLLECTION]['get']['x-sakura-raw-json-query']
    assert query['standardQueryBuilderSupported'] is False
    assert query['example']=={'From':0,'Count':1}
    assert query['encodedSuffix']=='?%7B%22From%22%3A0%2C%22Count%22%3A1%7D'
    scheme=spec['components']['securitySchemes']['SakuraDummyProtocolMarker']
    assert scheme['type']=='http' and scheme['scheme']=='basic'
    assert 'does NOT authenticate' in scheme['description']
    assert not any('Sakura' in x.get('name','') and 'Token' in x.get('name','') for x in spec['components']['parameters'].values())


class SakuraReference(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.spec=json.loads((ROOT/'internal/server/apidocs/openapi.json').read_text())

    def test_simpledb_create_domain_adds_only_the_existing_bounded_operation(self):
        def form(spec):
            return spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']

        media = form(self.spec)
        value = media['examples']['CreateDomain']['value']
        validator(self.spec, media['schema']).validate(value)
        self.assertEqual(value, {'Action': 'CreateDomain', 'Version': '2009-04-15',
                                 'DomainName': 'scalar-practice-domain'})
        for label, change in (
            ('duplicate action', lambda f: f['schema']['properties']['Action']['enum'].append('CreateDomain')),
            ('extra operation', lambda f: f['examples'].update(DeleteDomain={'value': {'Action': 'DeleteDomain'}})),
            ('unbounded body', lambda f: f['examples']['CreateDomain']['value'].update(ItemName='unexpected')),
            ('misleading read hint', lambda f: f['examples']['CreateDomain'].update(summary='SimpleDB CreateDomain (read-only)')),
            ('hidden scope note', lambda f: f['schema']['properties']['DomainName'].update(description='Domain name')),
            ('default example reordered', lambda f: f['examples'].update(DescribeStacks=f['examples'].pop('DescribeStacks'))),
        ):
            with self.subTest(label=label), self.assertRaises(AssertionError):
                changed = copy.deepcopy(self.spec)
                change(form(changed))
                project_server_list(changed)
        preserved(self.spec)

    def test_ec2_preset_allows_only_bounded_read(self):
        post = self.spec['paths']['/']['post']
        media = 'application/x-www-form-urlencoded'
        form = post['requestBody']['content'][media]
        value = form['examples']['DescribeInstances']['value']
        self.assertEqual(value, {'Action': 'DescribeInstances', 'Version': '2016-11-15'})
        for label, change in (
            ('unsupported launch', lambda p, f: f['examples'].update(RunInstances={'value': {'Action': 'RunInstances'}})),
            ('unsupported filter', lambda p, f: f['examples']['DescribeInstances']['value'].update({'Filter.1.Name': 'tag:Name'})),
            ('missing service choice', lambda p, f: next(h for h in p['parameters'] if h.get('name') == 'X-Simulator-Service')['schema']['enum'].remove('ec2')),
            ('duplicate version', lambda p, f: f['schema']['properties']['Version']['enum'].append('2016-11-15')),
        ):
            with self.subTest(label=label):
                broken = copy.deepcopy(self.spec)
                p = broken['paths']['/']['post']
                change(p, p['requestBody']['content'][media])
                with self.assertRaises(AssertionError):
                    project_server_list(broken)
        project_server_list(self.spec)

    def test_single_server_list_preserves_every_old_path(self):
        server = self.spec['paths'][SERVER_COLLECTION]
        assert set(server) == {'parameters', 'get'}
        assert server['get']['operationId'] == 'SakuraListServers'
        for change in (
            lambda paths: paths.pop(SERVER_COLLECTION),
            lambda paths: paths[SERVER_COLLECTION].update(post={}),
            lambda paths: paths[COLLECTION]['get'].update(summary='mutated Disk'),
            lambda paths: paths.update({'/unrelated-new': {}}),
        ):
            broken = copy.deepcopy(self.spec)
            change(broken['paths'])
            with self.assertRaises(AssertionError):
                project_server_list(broken)
        project_server_list(self.spec)

    def test_server_list_navigation_rejects_missing_and_misgrouped_tag(self):
        for change in ('declaration', 'missing-group', 'wrong-group', 'duplicate'):
            broken = copy.deepcopy(self.spec)
            tag = 'Sakura Server metadata'
            owner = next(group for group in broken['x-tagGroups'] if group['name'] == 'Sakura Cloud')
            if change == 'declaration':
                broken['tags'] = [entry for entry in broken['tags'] if entry['name'] != tag]
            elif change == 'duplicate':
                owner['tags'].append(tag)
            else:
                owner['tags'].remove(tag)
                if change == 'wrong-group':
                    next(group for group in broken['x-tagGroups'] if group is not owner)['tags'].append(tag)
            with self.subTest(change=change), self.assertRaises(AssertionError):
                project_server_list(broken)

    def test_simpledb_write_cleanup_preservation_and_negative_controls(self):
        preserved(copy.deepcopy(self.spec))
        def form(s):
            return s['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
        for action in ('PutAttributes', 'DeleteDomain'):
            validator(self.spec, form(self.spec)['schema']).validate(form(self.spec)['examples'][action]['value'])
        for mutate in (
            lambda f: f['examples']['PutAttributes']['value'].update({'Attribute.1.Replace': 'false'}),
            lambda f: f['examples']['DeleteDomain']['value'].update(DomainName='shared-domain'),
            lambda f: f['schema']['properties']['Attribute.1.Replace'].update(type='boolean'),
            lambda f: f['schema']['properties']['Action']['enum'].append('PutAttributes'),
            lambda f: f['schema'].update(required=['Attribute.1.Name']),
            lambda f: f['examples']['DescribeInternetGateways']['value'].update(MaxResults=5),
            lambda f: f['schema']['properties']['NextToken'].update(description='changed'),
            lambda f: f['examples']['DescribeStacks']['value'].update(StackName='changed'),
        ):
            broken = copy.deepcopy(self.spec)
            mutate(form(broken))
            with self.assertRaises(AssertionError):
                preserved(broken)

    def test_kms_grant_and_deletion_projection_rejects_drift(self):
        root = ('paths', '/', 'post')
        examples = root + ('requestBody', 'content', JSON11, 'examples')
        operations = root + ('x-simulator-kms-operation-schemas',)
        schemas = ('components', 'schemas')

        def at(spec, path):
            for key in path:
                spec = spec[key]
            return spec

        def rejected(path, change):
            spec = copy.deepcopy(self.spec)
            change(at(spec, path))
            fingerprint = digest(spec)
            with self.assertRaises(AssertionError):
                preserved(spec)
            self.assertEqual(digest(spec), fingerprint)

        for path, name in ((examples, 'KMSCreateGrant'), (operations, 'RevokeGrant'), (schemas, 'KMSGrantEntry')):
            with self.subTest(path=path, name=name):
                rejected(path, lambda entries: entries.pop(name))
                rejected(path, lambda entries: entries[name].update(unreviewed=True))
                rejected(path, lambda entries: entries.update(UnreviewedKMS=copy.deepcopy(entries[name])))

        for path, name in (
                (root + ('requestBody', 'content', JSON11, 'schema', 'anyOf'), 'KMSCreateGrantInput'),
                (root + ('responses', '200', 'content', JSON11, 'schema', 'anyOf'), 'KMSGrantPage')):
            ref = {'$ref': '#/components/schemas/' + name}

            def swap_with_previous(branches):
                i = branches.index(ref)
                branches[i - 1], branches[i] = branches[i], branches[i - 1]

            with self.subTest(union=name):
                rejected(path, lambda branches: branches.remove(ref))
                rejected(path, lambda branches: branches.append(ref))
                rejected(path, swap_with_previous)

        metadata = schemas + ('KMSKeyMetadata', 'properties')
        for path, change in (
                (operations + ('DescribeKey', 'request'), lambda entry: entry.update({'$ref': '#/components/schemas/KMSKeyInput'})),
                (metadata + ('DeletionDate',), lambda entry: entry.update(type='string')),
                (metadata + ('KeyState', 'enum'), lambda states: states.reverse()),
                (examples + ('KMSListAliases', 'value'), lambda entry: entry.update(Limit=999)),
                (schemas + ('KMSListAliasesInput',), lambda entry: entry.update(additionalProperties=True)),
                (operations + ('Encrypt',), lambda entry: entry.update(target='unexpected')),
                (examples + ('SSMGetParameter', 'value'), lambda entry: entry.update(Name='different-parameter')),
                (('paths',), lambda paths: paths.update({'/unreviewed': {}}))):
            with self.subTest(inherited_or_revised=path):
                rejected(path, change)

    def test_aws_reference_reverses_only_the_four_reviewed_deltas(self):
        projected = copy.deepcopy(self.spec)
        project_before_function_urls(projected)
        # b8c89141, before the Lambda URL, IAM, ELBv2 and log retention changes.
        self.assertEqual(digest(projected), 'a5283366bcac2c3633d9147e979783a00835524effc4885bd4338bdab11d8ef9')

    def test_aws_reference_rejects_drift_before_rewriting_any_field(self):
        def reject(path, mutation):
            candidate = copy.deepcopy(self.spec)
            parent = candidate
            for key in path[:-1]:
                parent = parent[key]
            key = path[-1]
            if mutation == 'missing':
                del parent[key]
            elif mutation == 'duplicate':
                parent.append(copy.deepcopy(parent[key]))
            elif mutation == 'reordered':
                # Move the example to the front without changing its contents.
                first = parent.pop(key)
                rest = parent.copy()
                parent.clear()
                parent[key] = first
                parent.update(rest)
            elif isinstance(parent[key], dict):
                parent[key]['unreviewed'] = True
            else:
                parent[key] = 'unreviewed'
            before = json.dumps(candidate)
            with self.assertRaises(AssertionError):
                project_before_function_urls(candidate)
            self.assertEqual(json.dumps(candidate), before)

        paths = [path for path, _ in _AWS_ADDITIONS] + [entry[0] for entry in _AWS_DESCRIPTIONS] + [_AWS_TIMEOUT]
        self.assertEqual(len(set(paths)), 34)
        for path in paths:
            mutations = ['changed', 'missing']
            if isinstance(path[-1], int):
                mutations.append('duplicate')
            if path[-2] == 'examples':
                mutations.append('reordered')
            for mutation in mutations:
                with self.subTest(path=path, mutation=mutation):
                    reject(path, mutation)

    def test_default_storage_projection_rejects_changes_before_rewriting_fields(self):
        def delete_covered_path(doc):
            del doc["paths"]["/{bucket}"]["put"]

        def duplicate_selector(doc):
            parameters = doc["paths"]["/{bucket}"]["get"]["parameters"]
            selector = next(p for p in parameters if p.get("name") == "default-storage-class")
            parameters.insert(0, copy.deepcopy(selector))

        def change_example(doc):
            media = doc["paths"]["/{bucket}"]["get"]["responses"]["200"]["content"]["application/xml"]
            media["examples"]["defaultStorageClass"]["value"] = "<unreviewed />"

        for change in (delete_covered_path, duplicate_selector, change_example):
            with self.subTest(change=change.__name__):
                candidate = copy.deepcopy(self.spec)
                project_before_function_urls(candidate)
                change(candidate)
                before = copy.deepcopy(candidate)
                with self.assertRaisesRegex(AssertionError, "S3 default storage class field"):
                    project_before_s3_default_storage_class(candidate, digest)
                self.assertEqual(candidate, before)
        preserved(self.spec)

    def test_all_existing_operations_components_and_28_templates_are_exact(self):
        preserved(self.spec)

    def test_read_only_simpledb_select_projection(self):
        def form(d):
            return d['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
        example = form(self.spec)['examples']['Select']['value']
        validator(self.spec, form(self.spec)['schema']).validate(example)
        self.assertEqual(example, {'Action': 'Select', 'Version': '2009-04-15',
            'SelectExpression': 'select itemName() from `example-domain` limit 25', 'ConsistentRead': 'true'})
        preceding = copy.deepcopy(self.spec)
        project_before_function_urls(preceding)
        project_iam_key_metadata(preceding)
        project_monitoring(preceding)
        project_simpledb_create_domain(preceding)
        project_ec2_describe_instances(preceding)
        project_simpledb_get_attributes(preceding)
        project_simpledb_select(copy.deepcopy(preceding))
        for change in (
            lambda f: f['schema']['properties']['Action']['enum'].append('Select'),
            lambda f: f['schema']['properties'].pop('ConsistentRead'),
            lambda f: f['schema']['properties']['NextToken'].update(type='integer'),
            lambda f: f['examples']['Select']['value'].update(Action='DeleteAttributes'),
            lambda f: f['examples']['Select']['value'].update(DomainName='elsewhere'),
        ):
            changed = copy.deepcopy(preceding)
            change(form(changed))
            with self.assertRaises(AssertionError):
                project_simpledb_select(changed)

    def test_read_only_simpledb_get_attributes_preserves_previous_presets(self):
        def form(spec):
            return spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']

        actual = form(self.spec)
        example = actual['examples']['GetAttributes']['value']
        validator(self.spec, actual['schema']).validate(example)
        self.assertEqual(example, {'Action': 'GetAttributes', 'Version': '2009-04-15',
                                   'DomainName': 'scalar-practice-domain', 'ItemName': 'scalar-practice-item',
                                   'ConsistentRead': 'true'})
        preceding = copy.deepcopy(self.spec)
        project_before_function_urls(preceding)
        project_iam_key_metadata(preceding)
        project_monitoring(preceding)
        project_simpledb_create_domain(preceding)
        project_ec2_describe_instances(preceding)
        project_simpledb_get_attributes(copy.deepcopy(preceding))
        preserved(self.spec)
        for label, change in (
            ('missing action', lambda f: f['schema']['properties']['Action']['enum'].remove('GetAttributes')),
            ('duplicate action', lambda f: f['schema']['properties']['Action']['enum'].append('GetAttributes')),
            ('foreign write', lambda f: f['examples']['GetAttributes']['value'].update(Action='PutAttributes')),
            ('write controls', lambda f: f['examples']['GetAttributes']['value'].update({'Expected.Exists': 'false'})),
            ('wrong default', lambda f: f['examples'].update(DescribeStacks=f['examples'].pop('DescribeStacks'))),
            ('unbounded item name', lambda f: f['schema']['properties']['ItemName'].pop('maxLength')),
            ('changed authority note', lambda f: f['examples']['GetAttributes'].update(description='unreviewed')),
            ('changed shared field', lambda f: f['schema']['properties']['DomainName'].update(description='unreviewed')),
            ('changed consistency note', lambda f: f['schema']['properties']['ConsistentRead'].update(description='unreviewed')),
        ):
            changed = copy.deepcopy(self.spec)
            change(form(changed))
            with self.subTest(change=label), self.assertRaises(AssertionError):
                preserved(changed)

    def test_simpledb_projection_cannot_hide_missing_changed_or_inherited_contracts(self):
        def post(spec):
            return spec['paths']['/']['post']

        def service(spec):
            return next(p for p in post(spec)['parameters'] if p.get('name') == 'X-Simulator-Service')

        def form(spec):
            return post(spec)['requestBody']['content']['application/x-www-form-urlencoded']

        def response(spec):
            return post(spec)['responses']['200']['content']

        for label, change in (
            ('missing selector', lambda spec: service(spec)['schema']['enum'].remove('sdb')),
            ('duplicate selector', lambda spec: service(spec)['schema']['enum'].append('sdb')),
            ('selector promoted to default', lambda spec: service(spec)['schema']['enum'].insert(
                0, service(spec)['schema']['enum'].pop())),
            ('missing action', lambda spec: form(spec)['schema']['properties']['Action']['enum'].remove('ListDomains')),
            ('wrong query version', lambda spec: form(spec)['schema']['properties']['Version']['enum'].__setitem__(-1, '2020-01-01')),
            ('missing form example', lambda spec: form(spec)['examples'].pop('ListDomains')),
            ('missing metadata action', lambda spec: form(spec)['schema']['properties']['Action']['enum'].remove('DomainMetadata')),
            ('missing metadata field', lambda spec: form(spec)['schema']['properties'].pop('DomainName')),
            ('wrong metadata domain field shape', lambda spec: form(spec)['schema']['properties']['DomainName'].update(type='integer')),
            ('missing metadata example', lambda spec: form(spec)['examples'].pop('DomainMetadata')),
            ('changed metadata action', lambda spec: form(spec)['examples']['DomainMetadata']['value'].update(Action='ListDomains')),
            ('extra metadata form field', lambda spec: form(spec)['examples']['DomainMetadata']['value'].update(Unexpected='bad')),
            ('changed metadata permission note', lambda spec: form(spec)['examples']['DomainMetadata'].update(description='changed')),
            ('extra form field', lambda spec: form(spec)['examples']['ListDomains']['value'].update(Unexpected='bad')),
            ('changed access note', lambda spec: form(spec)['examples']['ListDomains'].update(description='changed')),
            ('missing XML media', lambda spec: response(spec).pop('text/xml')),
            ('unreviewed XML addition', lambda spec: response(spec)['text/xml']['examples'].update(
                Unexpected={'value': '<unexpected/>'})),
            ('inherited CloudFormation example changed', lambda spec: form(spec)['examples']['DescribeStacks']['value'].update(
                StackName='unexpected')),
            # Keep the batch projection's required union structurally valid so
            # the inherited digest rejects the change as an assertion.
            ('inherited JSON media changed', lambda spec: response(spec)['application/x-amz-json-1.0'].update(
                description='unreviewed media description')),
            ('inherited non-root path changed', lambda spec: spec['paths']['/{bucket}']['put'].update(
                summary='unreviewed description')),
        ):
            broken = copy.deepcopy(self.spec)
            change(broken)
            with self.subTest(change=label), self.assertRaises(AssertionError):
                preserved(broken)

    def test_simpledb_delete_attributes_preset_is_one_conditional_pair(self):
        def examples(spec):
            return spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']['examples']

        value = examples(self.spec)['DeleteAttributes']['value']
        self.assertEqual(value, {
            'Action': 'DeleteAttributes', 'Version': '2009-04-15',
            'DomainName': 'example-domain', 'ItemName': 'example-item',
            'Attribute.1.Name': 'example-attribute', 'Attribute.1.Value': 'replace-with-current-value',
            'Expected.Name': 'example-attribute', 'Expected.Value': 'replace-with-current-value',
        })
        for label, change in (
            ('missing preset', lambda x: x.pop('DeleteAttributes')),
            ('missing row selector', lambda x: x['DeleteAttributes']['value'].pop('Attribute.1.Name')),
            ('unconditional delete', lambda x: x['DeleteAttributes']['value'].pop('Expected.Value')),
            ('wrong expected value', lambda x: x['DeleteAttributes']['value'].update({'Expected.Value': 'elsewhere'})),
            ('unreviewed extra input', lambda x: x['DeleteAttributes']['value'].update(Unexpected='extra')),
            ('changed authority note', lambda x: x['DeleteAttributes'].update(description='unreviewed')),
        ):
            broken = copy.deepcopy(self.spec)
            change(examples(broken))
            with self.subTest(change=label), self.assertRaisesRegex(AssertionError, 'SimpleDB DeleteAttributes preset changed'):
                project_server_list(broken)

    def test_document_version_projection_cannot_hide_reference_or_inherited_drift(self):
        name = 'SSMListDocumentVersions'

        def root(spec):
            return spec['paths']['/']['post']

        def request(spec):
            return root(spec)['requestBody']['content'][JSON11]

        def response(spec):
            return root(spec)['responses']['200']['content'][JSON11]

        def move_version(spec):
            union = response(spec)['schema']['anyOf']
            ref = {'$ref': '#/components/schemas/' + name + 'Output'}
            union.remove(ref)
            union.insert(0, ref)

        for label, change, expected in (
            ('missing request', lambda s: request(s)['examples'].pop(name), 'reference changed'),
            ('wrong target', lambda s: request(s)['examples'][name].update(summary='X-Amz-Target: other'), 'reference changed'),
            ('invented response', lambda s: response(s)['examples'][name]['value'].update(Content='new'), 'reference changed'),
            ('weakened input', lambda s: s['components']['schemas'][name + 'Input'].update(additionalProperties=True), 'reference changed'),
            ('widened version model', lambda s: s['components']['schemas']['SSMDocumentVersionInfo']['properties']['DocumentFormat'].update(enum=['JSON', 'YAML']), 'reference changed'),
            ('missing output model', lambda s: s['components']['schemas'].pop(name + 'Output'), 'reference changed'),
            ('wrong IAM permission', lambda s: root(s)['x-simulator-ssm-document-operation-schemas']['AmazonSSM.ListDocumentVersions'].update(permission='unreviewed'), 'reference changed'),
            ('duplicate request reference', lambda s: request(s)['schema']['anyOf'].append({'$ref': '#/components/schemas/' + name + 'Input'}), 'union binding changed'),
            ('moved response reference', move_version, 'union order changed'),
            ('changed operation text', lambda s: root(s).update(description=root(s)['description'].replace('the preset does not create anything', 'the preset writes a parent')), 'description changed'),
            ('changed previous SSM operation', lambda s: request(s)['examples']['SSMListDocuments']['value'].update(MaxResults=49), 'Pre-existing reference paths changed'),
            ('unreviewed similar schema', lambda s: s['components']['schemas'].update(SSMUnreviewedVersion={'type': 'object'}), 'Pre-existing reference spec changed'),
        ):
            broken = copy.deepcopy(self.spec)
            change(broken)
            error = expected if expected.startswith('Pre-existing') else 'SSM ListDocumentVersions ' + expected
            with self.subTest(change=label), self.assertRaisesRegex(AssertionError, error):
                project_server_list(broken)

    def test_sqs_batch_projection_cannot_hide_contract_or_inherited_drift(self):
        def media(spec):
            return spec['paths']['/']['post']['requestBody']['content']['application/x-amz-json-1.0']
        def schema(spec):
            return spec['components']['schemas']['SQSDeleteMessageBatchRequest']
        for label, change in (
            ('missing batch example', lambda spec: media(spec)['examples'].pop('DeleteMessageBatch')),
            ('wrong target', lambda spec: media(spec)['examples']['DeleteMessageBatch'].update(summary='wrong target')),
            ('missing Id', lambda spec: schema(spec)['properties']['Entries']['items']['required'].remove('Id')),
            ('relaxed entry bound', lambda spec: schema(spec)['properties']['Entries'].update(maxItems=11)),
            ('relaxed fields', lambda spec: schema(spec).update(additionalProperties=True)),
            ('missing result partition', lambda spec: spec['components']['schemas']['SQSDeleteMessageBatchResult']['required'].remove('Failed')),
            ('wrong IAM action', lambda spec: spec['paths']['/']['post']['x-simulator-sqs-operation-schemas']['DeleteMessageBatch'].update(permission='sqs:DeleteMessageBatch')),
            ('missing request branch', lambda spec: media(spec)['schema']['anyOf'].pop()),
            ('duplicate request branch', lambda spec: media(spec)['schema']['anyOf'].append({'$ref': '#/components/schemas/SQSDeleteMessageBatchRequest'})),
            ('missing response branch', lambda spec: spec['paths']['/']['post']['responses']['200']['content']['application/x-amz-json-1.0']['schema']['anyOf'].pop()),
            ('changed existing SQS', lambda spec: media(spec)['examples']['SendMessage']['value'].update(MessageBody='changed')),
            ('changed DynamoDB', lambda spec: media(spec)['examples']['DynamoDBGetItem']['value'].update(TableName='changed')),
            ('changed other reference', lambda spec: spec['paths']['/{bucket}']['put'].update(summary='changed')),
            ('unreviewed component', lambda spec: spec['components']['schemas'].update(UnreviewedBatchExtension={'type': 'string'})),
        ):
            broken = copy.deepcopy(self.spec)
            change(broken)
            with self.subTest(change=label), self.assertRaises(AssertionError):
                preserved(broken)

    def test_secret_update_projection_rejects_missing_changed_and_extra_contracts(self):
        def request(spec):
            return spec['paths']['/']['post']['requestBody']['content'][JSON11]
        def response(spec):
            return spec['paths']['/']['post']['responses']['200']['content'][JSON11]
        def mapping(spec):
            return spec['paths']['/']['post']['x-simulator-secrets-operation-schemas']
        for label, change in (
            ('changed service description', lambda spec: next(t for t in spec['tags'] if t['name'] == 'Secrets Manager').update(description='changed')),
            ('missing request', lambda spec: request(spec)['examples'].pop('UpdateSecret')),
            ('wrong target', lambda spec: request(spec)['examples']['UpdateSecret'].update(summary='wrong')),
            ('changed request', lambda spec: request(spec)['examples']['UpdateSecret']['value'].update(Description='changed')),
            ('missing response', lambda spec: response(spec)['examples'].pop('UpdateSecret')),
            ('version response', lambda spec: response(spec)['examples']['UpdateSecret']['value'].update(VersionId='fake')),
            ('missing input', lambda spec: spec['components']['schemas'].pop('SecretsUpdateSecretInput')),
            ('relaxed input', lambda spec: spec['components']['schemas']['SecretsUpdateSecretInput'].update(additionalProperties=True)),
            ('missing output', lambda spec: spec['components']['schemas'].pop('SecretsUpdateSecretOutput')),
            ('relaxed output', lambda spec: spec['components']['schemas']['SecretsUpdateSecretOutput'].update(additionalProperties=True)),
            ('missing mapping', lambda spec: mapping(spec).pop('secretsmanager.UpdateSecret')),
            ('wrong permission', lambda spec: mapping(spec)['secretsmanager.UpdateSecret'].update(permission='allow all')),
            ('missing request union', lambda spec: request(spec)['schema']['anyOf'].pop()),
            ('missing response union', lambda spec: response(spec)['schema']['anyOf'].pop()),
            ('duplicate request union', lambda spec: request(spec)['schema']['anyOf'].append({'$ref': '#/components/schemas/SecretsUpdateSecretInput'})),
            ('duplicate response union', lambda spec: response(spec)['schema']['anyOf'].append({'$ref': '#/components/schemas/SecretsUpdateSecretOutput'})),
            ('changed inherited secret', lambda spec: request(spec)['examples']['DescribeSecret']['value'].update(SecretId='changed')),
            ('unreviewed schema', lambda spec: spec['components']['schemas'].update(UnreviewedSecretsExtension={'type': 'string'})),
        ):
            broken = copy.deepcopy(self.spec)
            change(broken)
            with self.subTest(change=label), self.assertRaises(AssertionError):
                preserved(broken)

    def test_log_stream_addition_cannot_hide_missing_or_changed_contracts(self):
        def media(spec):
            return spec['paths']['/']['post']['requestBody']['content'][JSON11]
        for label, change in (
            ('missing example', lambda spec: media(spec)['examples'].pop('LogsDeleteLogStream')),
            ('wrong target', lambda spec: media(spec)['examples']['LogsDeleteLogStream'].update(summary='wrong target')),
            ('changed static resource', lambda spec: media(spec)['examples']['LogsDeleteLogStream']['value'].update(logStreamName='different')),
            ('missing schema', lambda spec: spec['components']['schemas'].pop('LogsDeleteLogStreamRequest')),
            ('relaxed schema', lambda spec: spec['components']['schemas']['LogsDeleteLogStreamRequest'].update(additionalProperties=True)),
            ('missing required field', lambda spec: spec['components']['schemas']['LogsDeleteLogStreamRequest']['required'].remove('logStreamName')),
            ('missing union branch', lambda spec: media(spec)['schema']['anyOf'].pop()),
            ('duplicate union branch', lambda spec: media(spec)['schema']['anyOf'].append({'$ref':'#/components/schemas/LogsDeleteLogStreamRequest'})),
            ('changed inherited stream operation', lambda spec: media(spec)['examples']['LogsCreateLogStream']['value'].update(logStreamName='changed')),
            ('unreviewed component', lambda spec: spec['components']['schemas'].update(UnreviewedLogsExtension={'type':'string'})),
        ):
            broken=copy.deepcopy(self.spec)
            change(broken)
            with self.subTest(change=label),self.assertRaises(AssertionError):
                preserved(broken)

    def test_five_native_routes_scope_auth_and_nonform_query(self):
        native_shape(self.spec)

    def test_every_new_request_and_response_example_validates(self):
        count=0
        for _,_,op in operations(self.spec):
            if op['operationId'] not in NEW_IDS:continue
            containers=[op['requestBody']] if 'requestBody' in op else []
            containers+=list(op['responses'].values())
            for container in containers:
                for media in container.get('content',{}).values():
                    schema=media['schema']
                    check=validator(self.spec,schema)
                    for example in media.get('examples',{}).values():
                        check.validate(example['value']);count+=1
                    if 'example' in media:check.validate(media['example']);count+=1
        self.assertGreater(count,40)

    def test_create_update_neutral_and_empty_description_contract(self):
        check=validator(self.spec,{'$ref':'#/components/schemas/SakuraCreateDiskRequest'})
        base={'Name':'dummy','Plan':{'ID':4},'SizeMB':20480}
        for icon in (None,{}, {'ID':0}, {'ID':0,'Tags':[]}):
            check.validate({'Disk':{**base,'Icon':icon}})
        check.validate({'Disk':{**base,'Plan':{'ID':'4'}},'KMSKey':{},'DistantFrom':[]})
        update=validator(self.spec,{'$ref':'#/components/schemas/SakuraUpdateDiskRequest'})
        update.validate({'Disk':{}})
        update.validate({'Disk':{'Description':''}})
        for labels in ({'Tags':['tag'],'Icon':{'ID':1}},{'Tags':None,'Icon':{'ID':'12'}}):
            update.validate({'Disk':labels})
            check.validate({'Disk':{**base,**labels,'Server':{'ID':'3'}}})
        for bad in ({'Description':None},{'Name':''},{'Plan':{'ID':4}},{'SizeMB':20480},{'Server':{'ID':'3'}}):
            with self.subTest(bad=bad),self.assertRaises(ValidationError):update.validate({'Disk':bad})

    def test_unsupported_options_and_default_lookalikes_are_rejected(self):
        check=validator(self.spec,{'$ref':'#/components/schemas/SakuraCreateDiskRequest'})
        base={'Name':'dummy','Plan':{'ID':4},'SizeMB':20480}
        for extra in ({'Plan':{'ID':2}}, {'SizeMB':True}, {'SizeMB':1}, {'Description':None}, {'Availability':'available'}, {'Icon':{'ID':'0'}}, {'Icon':{'ID':-1}}, {'Icon':{'ID':0,'Tags':None}}, {'Icon':{'ID':0,'Tags':['tag']}}, {'Icon':{'ID':0,'Name':''}}, {'Tags':['tag']*11}, {'Tags':['']}, {'Server':{'ID':1,'Name':'x'}}, {'name':'wrongcase'}):
            with self.subTest(extra=extra),self.assertRaises(ValidationError):check.validate({'Disk':{**base,**extra}})
        with self.assertRaises(ValidationError):check.validate({'Disk':base,'KMSKey':{'ID':0}})
        # Structural JSON Schema cannot distinguish lexical JSON4 from4.0 or4e0;
        # native-parser tests own that stricter constraint, explicitly documented.
        self.assertIn('lexical',self.spec['components']['schemas']['SakuraNeutralIcon']['description'])

    def test_no_readiness_or_private_fields_and_actual_success_envelopes(self):
        disk=self.spec['paths'][COLLECTION]['post']['responses']['201']['content']['application/json']['examples']['StaticResult']['value']['Disk']
        check=validator(self.spec,{'$ref':'#/components/schemas/SakuraDisk'})
        for field in ('Availability','Server','Storage','Generation','Owner'):
            with self.subTest(field=field),self.assertRaises(ValidationError):check.validate({**disk,field:'fake'})
        created=validator(self.spec,{'$ref':'#/components/schemas/SakuraCreateDiskResult'})
        with self.assertRaises(ValidationError):created.validate({'Disk':disk,'Success':True,'is_ok':True})
        removed=validator(self.spec,{'$ref':'#/components/schemas/SakuraDeleteDiskResult'})
        removed.validate({'Success':True,'is_ok':True})
        with self.assertRaises(ValidationError):removed.validate({'Success':'Created','is_ok':True})

    def test_negative_controls_detect_legacy_changes_fake_query_and_readiness(self):
        broken=copy.deepcopy(self.spec)
        media=broken['paths']['/']['post']['requestBody']['content'][JSON11]
        media['examples']['ListSecretVersionIds']['value']['UnexpectedField']=True
        with self.assertRaises(AssertionError):preserved(broken)
        broken=copy.deepcopy(self.spec)
        broken['paths'][COLLECTION]['get']['parameters'].append({'name':'From','in':'query','schema':{'type':'integer'}})
        with self.assertRaises(AssertionError):native_shape(broken)
        broken=copy.deepcopy(self.spec)
        broken['components']['schemas']['SakuraDisk']['properties']['Availability']={'const':'available'}
        with self.assertRaises(AssertionError):native_shape(broken)
        broken=copy.deepcopy(self.spec)
        broken['paths'][ITEM]['delete']['requestBody']={'content':{}}
        with self.assertRaises(AssertionError):native_shape(broken)

    def test_multipart_extension_cannot_hide_unreviewed_native_changes(self):
        for change in (
            lambda paths: paths['/{bucket}/{key}'].pop('post'),
            lambda paths: paths['/{bucket}/{key}']['post'].update(tags=['S3']),
            lambda paths: paths['/{bucket}']['get']['parameters'].append({'name':'unexpected','in':'query','schema':{'type':'string'}}),
            lambda paths: paths['/{bucket}/{key}']['get']['responses'].update({'200':{'description':'fake static success'}}),
            lambda paths: next(p for p in paths['/{bucket}/{key}']['post']['parameters'] if p.get('name')=='X-Simulator-Region')['schema'].update(default='eu-west-1'),
        ):
            broken=copy.deepcopy(self.spec)
            change(broken['paths'])
            with self.assertRaises(AssertionError):preserved(broken)

    def test_profile_extension_cannot_hide_unreviewed_reference_changes(self):
        form='application/x-www-form-urlencoded'
        for path in ('/', '/_simulator/providers/aws/'):
            for operation in ('CreateInstanceProfile', 'GetInstanceProfile',
                              'ListInstanceProfiles', 'DeleteInstanceProfile',
                              'AddRoleToInstanceProfile', 'RemoveRoleFromInstanceProfile',
                              'ListInstanceProfilesForRole'):
                broken=copy.deepcopy(self.spec)
                examples=broken['paths'][path]['post']['requestBody']['content'][form]['examples']
                examples.pop(operation)
                with self.subTest(path=path,operation=operation),self.assertRaises(AssertionError):
                    preserved(broken)
        for change in (
            lambda paths: paths['/']['post']['requestBody']['content'][form]['schema']['properties']['Action']['enum'].remove('CreateInstanceProfile'),
            lambda paths: paths['/']['post']['requestBody']['content'][form]['schema']['properties']['InstanceProfileName'].update(maxLength=129),
            lambda paths: paths['/_simulator/providers/aws/']['post']['requestBody']['content'][form]['examples']['AddRoleToInstanceProfile']['value'].update(RoleName='unreviewed-role'),
            lambda paths: paths['/_simulator/providers/aws/']['post']['requestBody']['content'][form]['examples'].pop('CreateRole'),
        ):
            broken=copy.deepcopy(self.spec)
            change(broken['paths'])
            with self.assertRaises(AssertionError):preserved(broken)

    def test_builtin_extension_cannot_hide_other_contract_changes(self):
        def properties(spec, title):
            content = spec['paths']['/_simulator/providers/aws/']['post']['requestBody']['content']
            branches = content['application/x-www-form-urlencoded']['schema']['oneOf']
            branch, = (item for item in branches if item['title'] == title)
            return branch['properties']

        for change in (
            lambda spec: spec['paths']['/2015-03-31/functions/{FunctionName}/invocations']['post']['responses'].update({'299': {'description': 'invented'}}),
            lambda spec: properties(spec, 'GetPolicy')['PolicyArn'].update(pattern='.*'),
            lambda spec: properties(spec, 'ListPolicies')['Scope'].update(enum=['Local','AWS','All']),
            lambda spec: spec['components']['schemas'].update(UnreviewedBuiltin={'type':'string'}),
            lambda spec: spec['paths']['/']['post']['responses'].update({'299': {'description':'invented'}}),
        ):
            broken=copy.deepcopy(self.spec)
            change(broken)
            with self.assertRaises(AssertionError):preserved(broken)


    def test_log_tail_extension_cannot_hide_unreviewed_reference_changes(self):
        path='/2015-03-31/functions/{FunctionName}/invocations'
        def log_type(op):
            return next(p for p in op['parameters'] if p.get('name')=='X-Amz-Log-Type')
        for label,change in (
            ('missing opt-in header', lambda op: op['parameters'].remove(log_type(op))),
            ('default disclosure', lambda op: log_type(op)['schema'].update(default='Tail')),
            ('lost None option', lambda op: log_type(op)['schema']['enum'].remove('None')),
            ('missing result header', lambda op: op['responses']['200']['headers'].pop('X-Amz-Log-Result')),
            ('unbounded output claim', lambda op: op.update(description=op['description'].replace('4096','8192'))),
            ('wrong result encoding', lambda op: op['responses']['200']['headers']['X-Amz-Log-Result']['schema'].update(type='object')),
            ('lost host authentication', lambda op: op['parameters'].remove({'$ref':'#/components/parameters/SimulatorToken'})),
            ('changed native operation', lambda op: op.update(operationId='UnreviewedInvoke')),
            ('changed response contract', lambda op: op['responses']['200'].update(description='Unreviewed response')),
        ):
            broken=copy.deepcopy(self.spec)
            change(broken['paths'][path]['post'])
            with self.subTest(change=label),self.assertRaises(AssertionError):
                preserved(broken)


if __name__=='__main__':unittest.main()
