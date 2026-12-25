"""Azure Files through the official azure-storage-file-share client.

Every operation of the data plane is called on the built simulator: the normal
use, the refusals, a restart, a second team, and the deletion of a share.
"""
from datetime import datetime, timezone
from hashlib import md5
from io import BytesIO

from azure.core.credentials import AzureNamedKeyCredential
from azure.storage.fileshare import ContentSettings, NTFSAttributes, ShareServiceClient
import requests

from azure_data import outsider, refused, teams, transport

ACCOUNT = 'tenkacloudlocal'
FIXTURE = 'cHVibGljIGZpeHR1cmUsIG5vdCBhIGtleQ=='
MIB = 1 << 20
LARGE = bytes(range(256)) * (9 * MIB // 256) + b'end'


def connect(team, token=None):
    return ShareServiceClient(f'{team.endpoint}/_simulator/providers/azure-files/{ACCOUNT}', credential=AzureNamedKeyCredential(ACCOUNT, FIXTURE),
                              transport=transport(team, team.token if token is None else token), retry_total=0)


def spans(ranges):
    return [(part.start, part.end) for part in ranges]


def shares(service):
    share = service.create_share('sales', quota=10, access_tier='Hot', metadata={'team': 'sales'})
    refused(409, service.create_share, 'sales')
    service.create_share('archive')
    properties = share.get_share_properties()
    assert (properties.name, properties.quota, properties.access_tier, properties.metadata, properties.protocols) == ('sales', 10, 'Hot', {'team': 'sales'}, ['SMB']), properties
    share.set_share_properties(quota=20, access_tier='Cool')
    share.set_share_metadata({'team': 'east & west'})
    listed = list(service.list_shares(include_metadata=True, results_per_page=1))
    assert [(item.name, item.quota, item.access_tier) for item in listed] == [('archive', 5120, 'TransactionOptimized'), ('sales', 20, 'Cool')], listed
    assert listed[1].metadata == {'team': 'east & west'} and listed[1].etag == share.get_share_properties().etag
    assert [item.name for item in service.list_shares(name_starts_with='sa')] == ['sales']
    refused(501, share.create_snapshot)
    refused(501, share.get_share_access_policy)
    refused(501, share.acquire_lease)
    refused(501, share.create_permission_for_share, 'O:BAG:SYD:')
    refused(501, service.get_service_properties)
    refused(501, service.list_shares, include_snapshots=True)
    return share


def files(share):
    reports = share.create_directory('Reports', metadata={'year': '2026'})
    refused(409, share.create_directory, 'reports')
    refused(404, share.create_directory, 'none/below')
    month = reports.create_subdirectory('Jan 1月')
    properties = month.get_directory_properties()
    assert properties.is_directory and properties.file_attributes == 'Directory' and properties.parent_id == reports.get_directory_properties().file_id

    # The client sends the content in ranges of 4 MiB, and reads it in parts.
    file = month.upload_file('売上 & 100%.bin', LARGE, metadata={'kind': 'raw'}, content_settings=ContentSettings(content_type='text/html', content_language='ja'), max_concurrency=2)
    download = file.download_file(max_concurrency=2)
    assert download.readall() == LARGE and download.properties.size == len(LARGE)
    assert file.download_file(offset=4 * MIB - 1, length=5, validate_content=True).readall() == LARGE[4 * MIB - 1:4 * MIB + 4]
    properties = file.get_file_properties()
    assert (properties.size, properties.metadata, properties.content_settings.content_type, properties.content_settings.content_language) == (len(LARGE), {'kind': 'raw'}, 'text/html', 'ja')
    file.set_http_headers(ContentSettings(content_type='application/json', content_md5=bytearray(md5(LARGE).digest())), file_attributes=NTFSAttributes(read_only=True))
    assert file.get_file_properties().file_attributes == 'ReadOnly'
    refused(409, file.delete_file)
    file.set_http_headers(ContentSettings(content_type='application/json'), file_attributes='None', file_creation_time=datetime(2001, 2, 3, 4, 5, 6, tzinfo=timezone.utc))
    properties = file.get_file_properties()
    assert properties.creation_time == datetime(2001, 2, 3, 4, 5, 6, tzinfo=timezone.utc) and properties.content_settings.content_language is None

    empty = month.upload_file('empty', b'')
    assert empty.download_file().readall() == b'' and empty.exists() and not month.get_file_client('nothing').exists()
    small = month.get_file_client('small')
    small.create_file(5, data=b'hello')
    assert small.download_file().readall() == b'hello'
    stream = BytesIO()
    small.download_file().readinto(stream)
    assert stream.getvalue() == b'hello'

    sparse = share.get_file_client('sparse')
    sparse.create_file(MIB)
    sparse.upload_range(b'x' * 1024, offset=512, length=1024, validate_content=True)
    sparse.upload_range(b'y', offset=MIB - 1, length=1)
    assert spans(sparse.list_ranges(results_per_page=1)) == [(512, 1535), (MIB - 512, MIB - 1)]
    sparse.clear_range(offset=512, length=512)
    assert spans(sparse.list_ranges(offset=0, length=4096)) == [(1024, 1535)]
    assert sparse.download_file().readall() == bytes(1024) + b'x' * 512 + bytes(MIB - 1537) + b'y'
    refused(416, sparse.upload_range, b'zz', offset=MIB - 1, length=2)
    sparse.resize_file(1100)
    assert sparse.download_file().readall() == bytes(1024) + b'x' * 76
    assert share.get_share_stats() == len(LARGE) + 5 + 1100

    items = {item.name: item for item in month.list_directories_and_files(include=['timestamps', 'ETag', 'Attributes'], results_per_page=2)}
    assert list(items) == ['empty', 'small', '売上 & 100%.bin'] and items['small'].size == 5 and items['small'].etag == small.get_file_properties().etag, items
    assert items['small'].file_attributes == 'Archive' and items['small'].last_write_time
    assert [(item.name, item.is_directory) for item in share.list_directories_and_files(name_starts_with='rep')] == [('Reports', True)]

    lease = small.acquire_lease(lease_id='11111111-1111-4111-8111-111111111111')
    refused(409, small.acquire_lease)
    refused(412, small.delete_file)
    refused(412, small.upload_range, b'H', offset=0, length=1)
    small.upload_range(b'H', offset=0, length=1, lease=lease)
    lease.change('22222222-2222-4222-8222-222222222222')
    assert small.get_file_properties().lease.state == 'leased'
    lease.release()
    lease = small.acquire_lease()
    lease.break_lease()
    small.set_file_metadata({'a': 'b'})

    copied = share.get_file_client('copy')
    result = copied.start_copy_from_url(small.url, metadata={'from': 'small'})
    assert result['copy_status'] == 'success' and copied.download_file().readall() == b'Hello'
    assert copied.get_file_properties().copy.id == result['copy_id']
    refused(501, copied.abort_copy, result['copy_id'])
    refused(400, copied.start_copy_from_url, 'https://example.invalid/tenkacloudlocal/sales/small')
    refused(501, copied.upload_range_from_url, small.url, offset=0, length=1, source_offset=0)
    refused(501, copied.list_handles)
    refused(501, share.get_file_client('link').create_symlink, 'copy')

    refused(409, copied.rename_file, 'sparse')
    renamed = copied.rename_file('sparse', overwrite=True)
    assert renamed.download_file().readall() == b'Hello' and renamed.get_file_properties().metadata == {'from': 'small'} and not copied.exists()
    refused(409, reports.rename_directory, 'Reports/Jan 1月/below')
    moved = reports.rename_directory('Results')
    assert moved.get_directory_properties().metadata == {'year': '2026'} and not reports.exists()
    refused(409, moved.delete_directory)
    assert share.get_file_client('results/JAN 1月/SMALL').download_file().readall() == b'Hello'
    share.get_file_client('results/jan 1月/empty').delete_file()
    refused(400, share.get_file_client('a|b').create_file, 0)


def main():
    with teams() as (a, b):
        service = connect(a)
        files(shares(service))
        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            share = connect(a, token).get_share_client('sales')
            refused(status, share.get_share_properties)
            refused(status, share.get_file_client('sparse').upload_range, b'x', offset=0, length=1)
            refused(status, share.get_file_client('sparse').download_file)
            refused(status, share.delete_share)
        assert not list(connect(b).list_shares()), 'a team sees the content of another team'
        a.stop()
        a.start()
        service = connect(a)
        share = service.get_share_client('sales')
        assert share.get_file_client('Results/Jan 1月/売上 & 100%.bin').download_file().readall() == LARGE
        page = requests.get(f'{a.endpoint}/_simulator/providers/azure-files/{ACCOUNT}/sales/sparse', headers={'X-Simulator-Token': a.token, 'x-ms-version': '2022-11-02'}, timeout=10,
                            proxies={'http': ''})
        assert page.content == b'Hello' and page.headers['Content-Security-Policy'] == "sandbox; default-src 'none'" and page.headers['x-ms-version'] == '2022-11-02'
        service.delete_share('sales')
        refused(404, share.get_file_client('sparse').download_file)
        assert not list(service.create_share('sales').list_directories_and_files()), 'a new share has old files'
    print('Azure Files passed: shares, directories, files, ranges, leases, copies, renames, lists, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
