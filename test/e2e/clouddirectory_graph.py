"""Amazon Cloud Directory through the real binary and boto3: an org chart.

One team builds a schema, publishes it, creates a directory and links units
and members into a graph, reads it back by path and by identifier, restarts
its process and reads the same graph again. A reader that may only Get and
List, a participant without permissions, a second team and another Region
see only what they are allowed to. Run by hand:

    python3 -B test/e2e/clouddirectory_graph.py

It needs dist/tenkacloud-simulator and the pinned boto3. No AWS account,
credentials or network.
"""
import tempfile

from aws_catalog import Team, refused


def unit_object(applied, directory, name, parent=None, link=None):
    args = {'DirectoryArn': directory, 'SchemaFacets': [{'SchemaArn': applied, 'FacetName': 'unit'}],
            'ObjectAttributeList': [{'Key': {'SchemaArn': applied, 'FacetName': 'unit', 'Name': 'name'}, 'Value': {'StringValue': name}}]}
    if parent:
        args.update(ParentReference={'Selector': parent}, LinkName=link)
    return args


def member_object(applied, directory, email, level, parent=None, link=None):
    args = {'DirectoryArn': directory, 'SchemaFacets': [{'SchemaArn': applied, 'FacetName': 'member'}],
            'ObjectAttributeList': [
                {'Key': {'SchemaArn': applied, 'FacetName': 'member', 'Name': 'email'}, 'Value': {'StringValue': email}},
                {'Key': {'SchemaArn': applied, 'FacetName': 'member', 'Name': 'level'}, 'Value': {'NumberValue': str(level)}}]}
    if parent:
        args.update(ParentReference={'Selector': parent}, LinkName=link)
    return args


def paths(cd, directory, selector):
    return [p['Path'] for p in cd.list_object_parent_paths(DirectoryArn=directory, ObjectReference={'Selector': selector})['PathToObjectIdentifiersList']]


def principal(team, name, actions):
    statement = [{'Effect': 'Allow', 'Action': actions, 'Resource': '*'}] if actions else [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statement})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-cd-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-cd-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            cd = team.client('clouddirectory')
            schema = cd.create_schema(Name='orgchart')['SchemaArn']
            cd.create_facet(SchemaArn=schema, Name='unit', ObjectType='NODE', Attributes=[
                {'Name': 'name', 'AttributeDefinition': {'Type': 'STRING', 'IsImmutable': True}, 'RequiredBehavior': 'REQUIRED_ALWAYS'}])
            cd.create_facet(SchemaArn=schema, Name='member', ObjectType='LEAF_NODE', Attributes=[
                {'Name': 'email', 'AttributeDefinition': {'Type': 'STRING'}, 'RequiredBehavior': 'REQUIRED_ALWAYS'},
                {'Name': 'level', 'AttributeDefinition': {'Type': 'NUMBER'}, 'RequiredBehavior': 'NOT_REQUIRED'}])
            published = cd.publish_schema(DevelopmentSchemaArn=schema, Version='1')['PublishedSchemaArn']
            created = cd.create_directory(SchemaArn=published, Name='orgchart')
            directory, applied, root = created['DirectoryArn'], created['AppliedSchemaArn'], created['ObjectIdentifier']

            # /hq/eng/platform and /hq/ops; a member works in two units.
            hq = cd.create_object(**unit_object(applied, directory, 'HQ', '/', 'hq'))['ObjectIdentifier']
            eng = cd.create_object(**unit_object(applied, directory, 'Engineering', '/hq', 'eng'))['ObjectIdentifier']
            cd.create_object(**unit_object(applied, directory, 'Platform', '/hq/eng', 'platform'))
            cd.create_object(**unit_object(applied, directory, 'Operations', '/hq', 'ops'))
            ana = cd.create_object(**member_object(applied, directory, 'ana@example.com', 5, '/hq/eng/platform', 'ana'))['ObjectIdentifier']
            cd.attach_object(DirectoryArn=directory, ParentReference={'Selector': '/hq/ops'}, ChildReference={'Selector': '$' + ana}, LinkName='ana')
            assert sorted(paths(cd, directory, '$' + ana)) == ['/hq/eng/platform/ana', '/hq/ops/ana']
            assert cd.get_object_information(DirectoryArn=directory, ObjectReference={'Selector': '/hq/ops/ana'})['ObjectIdentifier'] == ana
            refused('InvalidAttachmentException', lambda: cd.attach_object(DirectoryArn=directory, ParentReference={'Selector': '/hq/eng/platform'},
                                                                           ChildReference={'Selector': '$' + hq}, LinkName='loop'))
            refused('InvalidAttachmentException', lambda: cd.attach_object(DirectoryArn=directory, ParentReference={'Selector': '/hq/ops'},
                                                                           ChildReference={'Selector': '$' + eng}, LinkName='eng'))
            refused('NotNodeException', lambda: cd.list_object_children(DirectoryArn=directory, ObjectReference={'Selector': '$' + ana}))
            refused('FacetValidationException', lambda: cd.update_object_attributes(DirectoryArn=directory, ObjectReference={'Selector': '/hq'}, AttributeUpdates=[
                {'ObjectAttributeKey': {'SchemaArn': applied, 'FacetName': 'unit', 'Name': 'name'},
                 'ObjectAttributeAction': {'ObjectAttributeActionType': 'CREATE_OR_UPDATE', 'ObjectAttributeUpdateValue': {'StringValue': 'Renamed'}}}]))
            cd.update_object_attributes(DirectoryArn=directory, ObjectReference={'Selector': '$' + ana}, AttributeUpdates=[
                {'ObjectAttributeKey': {'SchemaArn': applied, 'FacetName': 'member', 'Name': 'level'},
                 'ObjectAttributeAction': {'ObjectAttributeActionType': 'CREATE_OR_UPDATE', 'ObjectAttributeUpdateValue': {'NumberValue': '6'}}}])

            # Ownership: an object of one directory is not found in another.
            second = cd.create_directory(SchemaArn=published, Name='orgchart-copy')['DirectoryArn']
            refused('ResourceNotFoundException', lambda: cd.get_object_information(DirectoryArn=second, ObjectReference={'Selector': '$' + ana}), 404)

            # A reader may read but not write; a participant without
            # permissions is refused before anything is disclosed.
            reader = team.client('clouddirectory', token=principal(team, 'cd-reader', ['clouddirectory:Get*', 'clouddirectory:List*']))
            assert sorted(reader.list_object_children(DirectoryArn=directory, ObjectReference={'Selector': '/hq'})['Children']) == ['eng', 'ops']
            refused('AccessDeniedException', lambda: reader.detach_object(DirectoryArn=directory, ParentReference={'Selector': '/hq/ops'}, LinkName='ana'), 403)
            nobody = team.client('clouddirectory', token=principal(team, 'cd-nobody', None))
            refused('AccessDeniedException', lambda: nobody.list_directories(), 403)
            refused('AccessDeniedException', lambda: nobody.get_directory(DirectoryArn=directory.replace('directory/', 'directory/x')), 403)

            # Another team and another Region see nothing of it.
            assert other.client('clouddirectory').list_directories()['Directories'] == []
            refused('ResourceNotFoundException', lambda: other.client('clouddirectory').list_object_children(DirectoryArn=directory, ObjectReference={'Selector': '/'}), 404)
            assert team.client('clouddirectory', region='eu-west-1').list_directories()['Directories'] == []

            # The graph survives a restart.
            team.stop()
            team.start()
            cd = team.client('clouddirectory')
            assert sorted(paths(cd, directory, '$' + ana)) == ['/hq/eng/platform/ana', '/hq/ops/ana']
            attrs = cd.get_object_attributes(DirectoryArn=directory, ObjectReference={'Selector': '/hq/ops/ana'},
                                             SchemaFacet={'SchemaArn': applied, 'FacetName': 'member'}, AttributeNames=['level'])['Attributes']
            assert attrs[0]['Value'] == {'NumberValue': '6'}, attrs
            assert cd.list_object_parent_paths(DirectoryArn=directory, ObjectReference={'Selector': '/'})['PathToObjectIdentifiersList'][0]['ObjectIdentifiers'] == [root]

            # Cleanup: detach, delete, disable, delete the directories and schemas.
            refused('ObjectNotDetachedException', lambda: cd.delete_object(DirectoryArn=directory, ObjectReference={'Selector': '$' + ana}))
            for parent in ('/hq/ops', '/hq/eng/platform'):
                cd.detach_object(DirectoryArn=directory, ParentReference={'Selector': parent}, LinkName='ana')
            cd.delete_object(DirectoryArn=directory, ObjectReference={'Selector': '$' + ana})
            for arn in (directory, second):
                cd.disable_directory(DirectoryArn=arn)
                cd.delete_directory(DirectoryArn=arn)
            assert [d['State'] for d in cd.list_directories()['Directories']] == ['DELETED', 'DELETED']
            cd.delete_schema(SchemaArn=published)
            for facet in ('unit', 'member'):
                cd.delete_facet(SchemaArn=schema, Name=facet)
            cd.delete_schema(SchemaArn=schema)
            assert cd.list_development_schema_arns()['SchemaArns'] == [] and cd.list_published_schema_arns()['SchemaArns'] == []
        finally:
            if team.process:
                team.stop()
            other.stop()
    print('Cloud Directory org chart: graph by path and identifier, refusals, two participants, a second team and Region, restart and cleanup passed through boto3')


if __name__ == '__main__':
    main()
