"""Azure Table Storage through the official azure-data-tables client.

Every operation of the data plane is called once on the built simulator: the
normal use, the refusals, a restart, a second team, and the deletion of a table.
"""
from base64 import b64encode
from datetime import datetime, timedelta, timezone
from uuid import UUID

from azure.core import MatchConditions
from azure.core.credentials import AzureNamedKeyCredential
from azure.data.tables import EdmType, EntityProperty, TableServiceClient, TableTransactionError, UpdateMode

from azure_data import outsider, refused, teams, transport

ACCOUNT = 'tenkacloudlocal'
FIXTURE = b64encode(b'public fixture, not a key').decode()
ITEM = {
    'PartitionKey': "o'clock", 'RowKey': 'é 1', 'Text': 'テーブル😀', 'Binary': b'\x00\xff', 'Yes': True, 'Whole': 5.0, 'Number': -7,
    'Long': EntityProperty(2**53 + 1, EdmType.INT64), 'Time': datetime(2026, 1, 2, 3, 4, 5, 250000, timezone.utc),
    'Id': UUID('c9da6455-213d-42c9-9a79-3e9149a57833'), 'None': None,
}


def connect(team, token=None):
    return TableServiceClient(f'{team.endpoint}/_simulator/providers/azure-table/{ACCOUNT}', credential=AzureNamedKeyCredential(ACCOUNT, FIXTURE),
                              transport=transport(team, team.token if token is None else token), retry_total=0)


def rows(entities):
    return [entity['RowKey'] for entity in entities]


def lifecycle(service):
    table = service.create_table('Items')
    refused(409, service.create_table, 'items')
    assert [t.name for t in service.list_tables()] == ['Items'] and not list(service.query_tables("TableName eq 'Other'"))

    table.create_entity(ITEM)
    refused(409, table.create_entity, ITEM)
    got = table.get_entity("o'clock", 'é 1')
    want = {name: value for name, value in ITEM.items() if value is not None}
    assert dict(got) == want, got
    assert type(got['Whole']) is float and abs(got.metadata['timestamp'] - datetime.now(timezone.utc)) < timedelta(minutes=5)
    assert dict(table.get_entity("o'clock", 'é 1', select=['Number', 'Missing'])) == {'Number': -7, 'Missing': None}

    # The client builds the entity tag from Timestamp when a list has none.
    listed = next(iter(table.list_entities()))
    table.update_entity({'PartitionKey': "o'clock", 'RowKey': 'é 1', 'Number': 8}, etag=listed.metadata['etag'], match_condition=MatchConditions.IfNotModified)
    refused(412, table.update_entity, listed, etag=listed.metadata['etag'], match_condition=MatchConditions.IfNotModified)
    refused(412, table.delete_entity, listed, etag=listed.metadata['etag'], match_condition=MatchConditions.IfNotModified)
    merged = table.get_entity("o'clock", 'é 1')
    assert (merged['Number'], merged['Text']) == (8, 'テーブル😀')
    table.update_entity({'PartitionKey': "o'clock", 'RowKey': 'é 1', 'Only': 1}, mode=UpdateMode.REPLACE)
    assert set(table.get_entity("o'clock", 'é 1')) == {'PartitionKey', 'RowKey', 'Only'}
    refused(404, table.update_entity, {'PartitionKey': 'p', 'RowKey': 'none'})
    table.upsert_entity({'PartitionKey': 'p', 'RowKey': 'upsert', 'A': 1})
    table.upsert_entity({'PartitionKey': 'p', 'RowKey': 'upsert', 'B': 2}, mode=UpdateMode.REPLACE)
    assert 'A' not in table.get_entity('p', 'upsert')
    table.delete_entity('p', 'upsert')
    refused(404, table.get_entity, 'p', 'upsert')

    table.submit_transaction([('create', {'PartitionKey': 'batch', 'RowKey': f'{n:03}', 'N': n, 'Even': n % 2 == 0, 'At': datetime(2026, 1, 1 + n % 28, tzinfo=timezone.utc)})
                              for n in range(100)])
    try:
        table.submit_transaction([('upsert', {'PartitionKey': 'batch', 'RowKey': '100'}), ('delete', {'PartitionKey': 'batch', 'RowKey': '000'}),
                                  ('create', {'PartitionKey': 'batch', 'RowKey': '001'})])
    except TableTransactionError as error:
        assert (error.index, error.status_code, error.error_code) == (2, 409, 'EntityAlreadyExists'), error
    else:
        raise AssertionError('a transaction with an existing entity succeeded')
    assert len(list(table.query_entities("PartitionKey eq 'batch'"))) == 100, 'a failed transaction left changes'
    pages = [rows(page) for page in table.query_entities("PartitionKey eq 'batch' and N ge @low", parameters={'low': 50}, results_per_page=30).by_page()]
    assert [len(page) for page in pages] == [30, 20] and pages[1][-1] == '099'
    assert rows(table.query_entities('Even eq true and N lt 5')) == ['000', '002', '004']
    assert rows(table.query_entities("At lt @day and N gt 28", parameters={'day': datetime(2026, 1, 2, tzinfo=timezone.utc)})) == ['056', '084']
    refused(400, table.query_entities, 'N add 1 eq 2')
    refused(400, table.create_entity, {'PartitionKey': 'a/b', 'RowKey': ''})
    refused(400, table.create_entity, {'PartitionKey': 'p', 'RowKey': 'large', 'Text': 'x' * 32769})
    refused(501, table.get_table_access_policy)
    refused(501, service.get_service_properties)
    return table


def main():
    with teams() as (a, b):
        lifecycle(connect(a))
        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            table = connect(a, token).get_table_client('Items')
            refused(status, table.get_entity, 'batch', '001')
            refused(status, table.upsert_entity, {'PartitionKey': 'batch', 'RowKey': '001'})
            refused(status, table.submit_transaction, [('upsert', {'PartitionKey': 'batch', 'RowKey': '001'})])
        assert not list(connect(b).list_tables()), 'a team sees the content of another team'
        a.stop()
        a.start()
        service = connect(a)
        assert service.get_table_client('Items').get_entity('batch', '007')['N'] == 7
        service.delete_table('Items')
        refused(404, service.get_table_client('Items').get_entity, 'batch', '007')
        assert not list(service.create_table('Items').list_entities()), 'a new table has old entities'
    print('Table Storage passed: tables, typed entities, conditions, filters, pages, transactions, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
