"""Azure App Configuration through the official azure-appconfiguration client.

Every operation of the data plane is called once on the built simulator: the
normal use, the refusals, a restart, a second team, and the deletion of a store.
"""
from base64 import b64encode
from datetime import datetime, timezone
import time

from azure.appconfiguration import (AzureAppConfigurationClient, ConfigurationSetting, ConfigurationSettingsFilter,
                                    FeatureFlagConfigurationSetting, SecretReferenceConfigurationSetting)
from azure.core import MatchConditions

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, refused, teams, transport

STORE = 'settings-1'
FIXTURE = b64encode(b'public fixture, not a key').decode()


def connect(team, token=None, store=STORE):
    endpoint = f'{team.endpoint}/_simulator/providers/azure-appconfig/{store}'
    return AzureAppConfigurationClient.from_connection_string(
        f'Endpoint={endpoint};Id=local;Secret={FIXTURE}', transport=transport(team, team.token if token is None else token), retry_total=0)


def names(items):
    return [(item.key, item.label) for item in items]


def lifecycle(c):
    blue = c.add_configuration_setting(ConfigurationSetting(key='app1/color', value='blue', label='prod', content_type='text/plain', tags={'env': 'prod'}))
    assert (blue.value, blue.content_type, blue.tags, blue.read_only) == ('blue', 'text/plain', {'env': 'prod'}, False) and blue.etag
    refused(412, c.add_configuration_setting, blue)
    c.set_configuration_setting(ConfigurationSetting(key='app1/color', value='green', label='test'))
    c.set_configuration_setting(ConfigurationSetting(key='app1/size,1', value='10', description='with a comma'))
    c.set_configuration_setting(FeatureFlagConfigurationSetting('beta', enabled=True))
    c.set_configuration_setting(SecretReferenceConfigurationSetting('app1/password', 'https://vault-1.vault.azure.net/secrets/password'))
    assert c.get_configuration_setting('app1/color', label='prod').value == 'blue'
    assert c.get_configuration_setting('.appconfig.featureflag/beta').enabled is True
    assert c.get_configuration_setting('app1/password').secret_id.endswith('/secrets/password'), 'the reference is not resolved'
    assert c.get_configuration_setting('app1/color', label='prod', etag=blue.etag, match_condition=MatchConditions.IfModified) is None
    refused(404, c.get_configuration_setting, 'app1/color')

    assert names(c.list_configuration_settings(key_filter='app1/color', label_filter='prod,test')) == [('app1/color', 'prod'), ('app1/color', 'test')]
    assert names(c.list_configuration_settings(key_filter='app1/*', label_filter='\0')) == [('app1/password', None), ('app1/size,1', None)]
    assert names(c.list_configuration_settings(key_filter=r'app1/size\,1')) == [('app1/size,1', None)]
    assert names(c.list_configuration_settings(tags_filter=['env=prod'], fields=['key'])) == [('app1/color', None)]
    refused(400, c.list_configuration_settings, key_filter='a*b')
    assert [label.name for label in c.list_labels()] == [None, 'prod', 'test']

    time.sleep(0.01)
    before = datetime.now(timezone.utc)
    time.sleep(0.01)
    changed = c.set_configuration_setting(ConfigurationSetting(key='app1/color', value='red', label='prod'), etag=blue.etag, match_condition=MatchConditions.IfNotModified)
    refused(412, c.set_configuration_setting, blue, etag=blue.etag, match_condition=MatchConditions.IfNotModified)
    assert c.get_configuration_setting('app1/color', label='prod', accept_datetime=before).value == 'blue'
    assert [r.value for r in c.list_revisions(key_filter='app1/color', label_filter='prod')] == ['red', 'blue']

    assert c.set_read_only(changed).read_only is True
    assert 'read-only' in str(refused(409, c.set_configuration_setting, blue))
    refused(409, c.delete_configuration_setting, 'app1/color', label='prod')
    assert c.set_read_only(changed, False).read_only is False

    snapshot = c.begin_create_snapshot('release-1', [ConfigurationSettingsFilter(key='app1/*', label='prod')], retention_period=3600, tags={'by': 'e2e'}).result()
    assert (snapshot.status, snapshot.items_count, snapshot.retention_period) == ('ready', 1, 3600)
    refused(409, c.begin_create_snapshot, 'release-1', [ConfigurationSettingsFilter(key='*')])
    assert c.delete_configuration_setting('app1/color', label='prod').value == 'red'
    assert c.delete_configuration_setting('app1/color', label='prod') is None
    assert [s.value for s in c.list_configuration_settings(snapshot_name='release-1')] == ['red']
    assert c.archive_snapshot('release-1').expires is not None
    assert [s.name for s in c.list_snapshots(name='release*', status=['archived'])] == ['release-1']
    assert c.recover_snapshot('release-1').status == 'ready' and c.get_snapshot('release-1').expires is None

    for number in range(101):
        c.set_configuration_setting(ConfigurationSetting(key=f'page/{number:03}', value=str(number)))
    pages, sizes, etags = c.list_configuration_settings(key_filter='page/*').by_page(), [], []
    for page in pages:
        sizes.append(len(list(page)))
        etags.append(pages.etag)
    assert sizes == [100, 1]
    # The client finds the changed page behind an unchanged one.
    c.set_configuration_setting(ConfigurationSetting(key='page/100', value='changed'))
    changes = [[s.value for s in page] for page in c.list_configuration_settings(key_filter='page/*').by_page(match_conditions=etags)]
    assert changes == [['changed']], changes
    refused(413, c.set_configuration_setting, ConfigurationSetting(key='large', value='v' * 10240))


def main():
    with teams() as (a, b):
        stores = management(a, 'appconfiguration').configuration_stores
        body = {'location': 'eastus', 'sku': {'name': 'Standard'}}
        refused(404, connect(a).get_configuration_setting, 'color')
        stores.begin_create(GROUP, STORE, body).result()
        lifecycle(connect(a))
        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            refused(status, connect(a, token).get_configuration_setting, 'app1/size,1')
            refused(status, connect(a, token).set_configuration_setting, ConfigurationSetting(key='app1/size,1', value='0'))
        management(b, 'appconfiguration').configuration_stores.begin_create(GROUP, STORE, body).result()
        assert not list(connect(b).list_configuration_settings()), 'a team sees the content of another team'
        a.stop()
        a.start()
        assert connect(a).get_configuration_setting('app1/size,1').value == '10'
        assert [s.value for s in connect(a).list_configuration_settings(snapshot_name='release-1')] == ['red']
        for settings, status in (({'disableLocalAuth': True}, 401), ({'publicNetworkAccess': 'Disabled'}, 403)):
            stores.begin_create(GROUP, STORE, {**body, 'properties': settings}).result()
            refused(status, connect(a).get_configuration_setting, 'app1/size,1')
        stores.begin_delete(GROUP, STORE).result()
        refused(404, connect(a).get_configuration_setting, 'app1/size,1')
        stores.begin_create(GROUP, STORE, body).result()
        assert not list(connect(a).list_revisions()) and not list(connect(a).list_snapshots())
    print('App Configuration passed: key-values, labels, locks, revisions, snapshots, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
