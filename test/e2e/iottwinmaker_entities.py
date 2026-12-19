"""Drive AWS IoT TwinMaker component types, entities and property queries through the built binary with boto3.

A workspace gets a component type hierarchy, entities in a parent-child tree with component property
values, entity and component listings, and GetPropertyValue reads that fall back to a definition's
default. The script restarts the binary and checks that everything survives, that another Region and
another team see nothing, and that the dependency checks on delete and the recursive delete hold.
No AWS account, credentials or network are used.
"""
import tempfile

from botocore.config import Config

from aws_catalog import Team, refused

NO_PREFIX = Config(inject_host_prefix=False)


def client(team, region='us-east-1'):
    return team.client('iottwinmaker', region=region, config=NO_PREFIX)


def entity_ids(sdk, **filters):
    """Follow nextToken two entities at a time; botocore has no paginator for ListEntities."""
    ids, token = [], None
    while True:
        page = sdk.list_entities(workspaceId='factory', maxResults=2, **filters, **({'nextToken': token} if token else {}))
        ids += [item['entityId'] for item in page['entitySummaries']]
        token = page.get('nextToken')
        if not token:
            return sorted(ids)


def value(sdk, entity, component, prop):
    reply = sdk.get_property_value(workspaceId='factory', entityId=entity, componentName=component, selectedProperties=[prop])
    return reply['propertyValues'][prop].get('propertyValue')


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            sdk = client(team)
            sdk.create_workspace(workspaceId='factory', description='Factory twin')
            sdk.create_component_type(workspaceId='factory', componentTypeId='com.example.equipment', componentTypeName='Equipment',
                                      propertyDefinitions={'site': {'dataType': {'type': 'STRING'}, 'defaultValue': {'stringValue': 'north'}}})
            created = sdk.create_component_type(workspaceId='factory', componentTypeId='com.example.pump', extendsFrom=['com.example.equipment'], isSingleton=True,
                                                propertyDefinitions={
                                                    'serial': {'dataType': {'type': 'STRING'}, 'isRequiredInEntity': True, 'isExternalId': True},
                                                    'rpm': {'dataType': {'type': 'INTEGER', 'unitOfMeasure': 'rpm'}, 'defaultValue': {'integerValue': 1200}},
                                                    'feeds': {'dataType': {'type': 'RELATIONSHIP'}},
                                                })
            assert created['state'] == 'CREATING', created
            pump_type = sdk.get_component_type(workspaceId='factory', componentTypeId='com.example.pump')
            assert pump_type['isAbstract'] is False and pump_type['propertyDefinitions']['site']['isInherited'] is True, pump_type
            sdk.create_component_type(workspaceId='factory', componentTypeId='com.example.remote',
                                      propertyDefinitions={'tag': {'dataType': {'type': 'STRING'}, 'isStoredExternally': True}})
            assert [t['componentTypeId'] for t in sdk.list_component_types(workspaceId='factory', filters=[{'isAbstract': True}])['componentTypeSummaries']] == ['com.example.remote']

            sdk.create_entity(workspaceId='factory', entityId='site', entityName='Site')
            sdk.create_entity(workspaceId='factory', entityId='tank', entityName='Tank', parentEntityId='site')
            pump = {'componentTypeId': 'com.example.pump', 'properties': {
                'serial': {'value': {'stringValue': 'SN-1'}},
                'feeds': {'value': {'relationshipValue': {'targetEntityId': 'tank'}}}}}
            sdk.create_entity(workspaceId='factory', entityId='pump-1', entityName='Pump 1', parentEntityId='site', components={'pump': pump}, tags={'team': 'a'})
            refused('ValidationException', lambda: sdk.create_entity(workspaceId='factory', entityName='Broken',
                                                                     components={'pump': {'componentTypeId': 'com.example.pump'}}), 400)
            refused('ValidationException', lambda: sdk.create_entity(workspaceId='factory', entityName='Remote',
                                                                     components={'r': {'componentTypeId': 'com.example.remote'}}), 400)
            refused('ConflictException', lambda: sdk.create_entity(workspaceId='factory', entityId='site', entityName='Again'), 409)

            entity = sdk.get_entity(workspaceId='factory', entityId='pump-1')
            assert entity['status']['state'] == 'ACTIVE' and entity['parentEntityId'] == 'site' and entity['hasChildEntities'] is False, entity
            assert entity['components']['pump']['properties']['serial']['value'] == {'stringValue': 'SN-1'}, entity
            assert sdk.get_entity(workspaceId='factory', entityId='site')['hasChildEntities'] is True
            assert entity_ids(sdk) == ['pump-1', 'site', 'tank']
            assert entity_ids(sdk, filters=[{'parentEntityId': 'site'}]) == ['pump-1', 'tank']
            assert entity_ids(sdk, filters=[{'externalId': 'SN-1'}]) == ['pump-1']
            assert [c['componentName'] for c in sdk.list_components(workspaceId='factory', entityId='pump-1')['componentSummaries']] == ['pump']
            props = sdk.list_properties(workspaceId='factory', entityId='pump-1', componentName='pump', maxResults=2)
            assert len(props['propertySummaries']) == 2 and props.get('nextToken'), props

            assert value(sdk, 'pump-1', 'pump', 'rpm') == {'integerValue': 1200}
            assert value(sdk, 'pump-1', 'pump', 'site') == {'stringValue': 'north'}
            sdk.update_entity(workspaceId='factory', entityId='pump-1', componentUpdates={'pump': {'propertyUpdates': {'rpm': {'value': {'integerValue': 900}}}}})
            assert value(sdk, 'pump-1', 'pump', 'rpm') == {'integerValue': 900}
            refused('ValidationException', lambda: sdk.get_property_value(workspaceId='factory', componentTypeId='com.example.pump', selectedProperties=['rpm']), 400)
            refused('ValidationException', lambda: sdk.update_component_type(workspaceId='factory', componentTypeId='com.example.pump',
                                                                             propertyDefinitions={'serial': {'dataType': {'type': 'STRING'}, 'isRequiredInEntity': True}}), 400)

            tokyo = client(team, region='ap-northeast-1')
            refused('ResourceNotFoundException', lambda: tokyo.get_entity(workspaceId='factory', entityId='pump-1'), 404)
            assert client(other).list_workspaces()['workspaceSummaries'] == []

            team.stop()
            team.start()
            sdk = client(team)
            assert value(sdk, 'pump-1', 'pump', 'rpm') == {'integerValue': 900}
            assert sdk.list_tags_for_resource(resourceARN=entity['arn'])['tags'] == {'team': 'a'}
            sdk.update_entity(workspaceId='factory', entityId='pump-1', componentUpdates={'pump': {'propertyUpdates': {'rpm': {'updateType': 'RESET_VALUE'}}}})
            assert value(sdk, 'pump-1', 'pump', 'rpm') == {'integerValue': 1200}

            refused('ValidationException', lambda: sdk.delete_component_type(workspaceId='factory', componentTypeId='com.example.equipment'), 400)
            refused('ValidationException', lambda: sdk.delete_entity(workspaceId='factory', entityId='site'), 400)
            refused('ValidationException', lambda: sdk.delete_workspace(workspaceId='factory'), 400)
            assert sdk.delete_entity(workspaceId='factory', entityId='site', isRecursive=True)['state'] == 'DELETING'
            assert entity_ids(sdk) == []
            for type_id in ('com.example.pump', 'com.example.equipment', 'com.example.remote'):
                sdk.delete_component_type(workspaceId='factory', componentTypeId=type_id)
            sdk.delete_workspace(workspaceId='factory')
            assert sdk.list_workspaces()['workspaceSummaries'] == []
        finally:
            team.stop()
            other.stop()
    print('IoT TwinMaker component type inheritance, entity tree, property defaults and updates, paging, restart, Region and team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
