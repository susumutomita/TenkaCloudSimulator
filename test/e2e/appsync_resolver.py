"""Drive an AWS AppSync schema and resolver path through the built simulator with the pinned boto3, across a restart.

Run by hand: python3 -B test/e2e/appsync_resolver.py (needs dist/tenkacloud-simulator).
No CI step runs this script; aws_catalog_fixtures.py covers the same operations.
The script covers the stored path; internal/aws/appsync_target_test.go sends queries.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

SCHEMA = b'''schema { query: Query mutation: Mutation }
type Order { id: ID! total: Float placed: AWSDateTime }
input NewOrder { total: Float! }
type Query { order(id: ID!): Order orders: [Order!]! }
type Mutation { placeOrder(input: NewOrder!): Order }
'''
REQUEST = '{\n  "version": "2018-05-29",\n  "payload": $util.toJson($context.arguments)\n}'
RESPONSE = '$util.toJson($context.result)'
CODE = 'export function request(ctx) { return { payload: ctx.args }; }\nexport function response(ctx) { return ctx.result; }'
FUNCTION = 'arn:aws:lambda:us-east-1:000000000000:function:orders'


def refused(code, status, function, **kwargs):
    try:
        function(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'expected {code}')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('appsync')
            api = sdk.create_graphql_api(name='orders', authenticationType='AWS_IAM')['graphqlApi']['apiId']
            assert sdk.get_schema_creation_status(apiId=api)['status'] == 'NOT_APPLICABLE'
            refused('NotFoundException', 404, sdk.create_resolver, apiId=api, typeName='Query', fieldName='order', dataSourceName='none')

            assert sdk.start_schema_creation(apiId=api, definition=b'type Query { order: Order }')['status'] == 'FAILED'
            failed = sdk.get_schema_creation_status(apiId=api)
            assert failed['status'] == 'FAILED' and 'line 1: type Order is not defined' in failed['details'], failed
            refused('NotFoundException', 404, sdk.get_introspection_schema, apiId=api, format='SDL')
            assert sdk.start_schema_creation(apiId=api, definition=SCHEMA)['status'] == 'SUCCESS'
            assert sdk.get_introspection_schema(apiId=api, format='SDL')['schema'].read() == SCHEMA
            refused('ValidationException', 400, sdk.get_introspection_schema, apiId=api, format='JSON')

            sdk.create_data_source(apiId=api, name='none', type='NONE')
            sdk.create_data_source(apiId=api, name='fn', type='AWS_LAMBDA', lambdaConfig={'lambdaFunctionArn': FUNCTION})
            created = sdk.create_resolver(apiId=api, typeName='Query', fieldName='order', dataSourceName='none',
                                          requestMappingTemplate=REQUEST, responseMappingTemplate=RESPONSE,
                                          cachingConfig={'ttl': 60, 'cachingKeys': ['$context.arguments.id']})['resolver']
            assert created['kind'] == 'UNIT' and created['requestMappingTemplate'] == REQUEST, created
            assert created['resolverArn'] == f'arn:aws:appsync:us-east-1:000000000000:apis/{api}/types/Query/resolvers/order', created
            sdk.create_resolver(apiId=api, typeName='Query', fieldName='orders', dataSourceName='fn')
            sdk.create_resolver(apiId=api, typeName='Mutation', fieldName='placeOrder', dataSourceName='none',
                                code=CODE, runtime={'name': 'APPSYNC_JS', 'runtimeVersion': '1.0.0'})

            refused('BadRequestException', 400, sdk.create_resolver, apiId=api, typeName='Query', fieldName='order', dataSourceName='none',
                    requestMappingTemplate=REQUEST, responseMappingTemplate=RESPONSE)
            refused('NotFoundException', 404, sdk.create_resolver, apiId=api, typeName='Query', fieldName='absent', dataSourceName='none',
                    requestMappingTemplate=REQUEST, responseMappingTemplate=RESPONSE)
            refused('NotFoundException', 404, sdk.create_resolver, apiId=api, typeName='Order', fieldName='id', dataSourceName='absent')
            refused('BadRequestException', 400, sdk.create_resolver, apiId=api, typeName='Order', fieldName='id', dataSourceName='none')
            refused('BadRequestException', 400, sdk.create_resolver, apiId=api, typeName='Order', fieldName='id', kind='PIPELINE',
                    pipelineConfig={'functions': []})
            refused('BadRequestException', 400, sdk.update_data_source, apiId=api, name='fn', type='NONE')
            refused('BadRequestException', 400, sdk.delete_data_source, apiId=api, name='none')
            # iam:PassRole is a dependent action of UpdateDataSource: a participant allowed only
            # appsync:UpdateDataSource cannot pass a role, an explicit deny on the role wins.
            learner, role = 'appsync-learner', 'arn:aws:iam::000000000000:role/appsync-source'
            update = {'Effect': 'Allow', 'Action': 'appsync:UpdateDataSource', 'Resource': '*'}

            def grant(*statements):
                team.control('PUT', f'/_simulator/v1/iam/principals/{learner}/policy', {'Version': '2012-10-17', 'Statement': list(statements)})
            grant(update)
            limited = team.client('appsync', token=team.control('POST', '/_simulator/v1/access', {'Principal': learner})['AccessToken'])
            refused('AccessDeniedException', 403, limited.update_data_source, apiId=api, name='none', type='NONE', serviceRoleArn=role)
            assert 'serviceRoleArn' not in sdk.get_data_source(apiId=api, name='none')['dataSource']
            grant(update, {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': role},
                  {'Effect': 'Deny', 'Action': 'iam:PassRole', 'Resource': role})
            refused('AccessDeniedException', 403, limited.update_data_source, apiId=api, name='none', type='NONE', serviceRoleArn=role)
            grant(update, {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': role})
            assert limited.update_data_source(apiId=api, name='none', type='NONE', serviceRoleArn=role)['dataSource']['serviceRoleArn'] == role
            limited.update_data_source(apiId=api, name='none', type='NONE')
            refused('BadRequestException', 400, sdk.create_graphql_api, name='t', authenticationType='AWS_IAM', tags={'aws:x': '1'})
            refused('BadRequestException', 400, sdk.update_resolver, apiId=api, typeName='Query', fieldName='orders', dataSourceName='fn',
                    syncConfig={'conflictHandler': 'LAMBDA', 'lambdaConflictHandlerConfig': {'lambdaConflictHandlerArn': 'a\x00'}})
            refused('UnknownOperationException', 501, sdk.evaluate_mapping_template, template=REQUEST, context='{}')
            refused('UnknownOperationException', 501, sdk.create_function, apiId=api, name='f', dataSourceName='none')
            assert sdk.start_schema_creation(apiId=api, definition=b'type Query { order: String }')['status'] == 'FAILED'

            pages = [page['resolvers'] for page in sdk.get_paginator('list_resolvers').paginate(
                apiId=api, typeName='Query', PaginationConfig={'PageSize': 1})]
            assert [[r['fieldName'] for r in page] for page in pages] == [['order'], ['orders']], pages
            assert not team.client('appsync', region='ap-northeast-1').list_graphql_apis()['graphqlApis']
            refused('NotFoundException', 404, team.client('appsync', region='ap-northeast-1').get_resolver, apiId=api, typeName='Query', fieldName='order')

            team.stop()
            team.start()
            sdk = team.client('appsync')
            assert sdk.get_introspection_schema(apiId=api, format='SDL')['schema'].read() == SCHEMA
            assert sdk.get_schema_creation_status(apiId=api)['status'] == 'FAILED'
            kept = sdk.get_resolver(apiId=api, typeName='Query', fieldName='order')['resolver']
            assert kept == created, (kept, created)
            assert sdk.get_resolver(apiId=api, typeName='Mutation', fieldName='placeOrder')['resolver']['code'] == CODE

            updated = sdk.update_resolver(apiId=api, typeName='Query', fieldName='order', dataSourceName='fn', maxBatchSize=5)['resolver']
            assert updated['dataSourceName'] == 'fn' and updated['maxBatchSize'] == 5 and 'requestMappingTemplate' not in updated, updated
            assert 'cachingConfig' not in updated, updated
            sdk.update_data_source(apiId=api, name='none', type='NONE', description='local values')
            assert sdk.get_data_source(apiId=api, name='none')['dataSource']['description'] == 'local values'

            sdk.delete_resolver(apiId=api, typeName='Query', fieldName='order')
            refused('NotFoundException', 404, sdk.get_resolver, apiId=api, typeName='Query', fieldName='order')
            refused('NotFoundException', 404, sdk.delete_resolver, apiId=api, typeName='Query', fieldName='order')
            sdk.delete_graphql_api(apiId=api)
            refused('NotFoundException', 404, sdk.get_resolver, apiId=api, typeName='Query', fieldName='orders')
            refused('NotFoundException', 404, sdk.get_schema_creation_status, apiId=api)
            team.stop()
            team.start()
            assert not team.client('appsync').list_graphql_apis()['graphqlApis']
        finally:
            if team.process is not None:
                team.stop()
    print('AWS AppSync schema and resolver path: ok')


if __name__ == '__main__':
    main()
