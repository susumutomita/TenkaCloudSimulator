"""Drive IVS channels, stream keys, playback keys and tags through the built simulator with the pinned boto3, across a restart.

Also reads the channel, its stream state and a playback key pair in the console and through the API reference.
The service-scripts job of a manual CI run starts it; aws_catalog_fixtures.py (make e2e) covers the same operations with the ivs fixture.
"""
import re
import subprocess
import tempfile

from playwright.sync_api import expect

from aws_catalog import Team, refused
from scalar_reference import Reference


def key_pair():
    """The documented commands: a private key on P-384 and its public half."""
    private = subprocess.run(['openssl', 'ecparam', '-name', 'secp384r1', '-genkey', '-noout'], check=True, capture_output=True).stdout
    return private.decode(), subprocess.run(['openssl', 'ec', '-pubout'], input=private, check=True, capture_output=True).stdout.decode()


def playback_keys(team, channel):
    sdk, realtime = team.client('ivs'), team.client('ivs-realtime')
    private, public = key_pair()
    refused('ValidationException', lambda: sdk.import_playback_key_pair(publicKeyMaterial=private), 400)
    pair = sdk.import_playback_key_pair(name='e2e-viewer', publicKeyMaterial=public, tags={'team': 'a'})['keyPair']
    assert re.fullmatch('([0-9a-f]{2}:){15}[0-9a-f]{2}', pair['fingerprint']) and pair['tags'] == {'team': 'a'}, pair
    assert sdk.list_playback_key_pairs()['keyPairs'] == [{key: pair[key] for key in ('arn', 'name', 'tags')}]
    for _ in range(2):
        sdk.import_playback_key_pair(publicKeyMaterial=public)
    refused('ServiceQuotaExceededException', lambda: sdk.import_playback_key_pair(publicKeyMaterial=public), 402)
    stage = realtime.create_stage(tags={'team': 'a'})['stage']['arn']
    # Both clients sign as ivs and use the same tag path.
    for client in (sdk, realtime):
        for arn in (pair['arn'], channel, stage):
            client.tag_resource(resourceArn=arn, tags={'env': 'dev'})
            assert client.list_tags_for_resource(resourceArn=arn)['tags'] == {'team': 'a', 'env': 'dev'}
            client.untag_resource(resourceArn=arn, tagKeys=['env'])
    refused('ResourceNotFoundException', lambda: sdk.list_tags_for_resource(resourceArn=stage + 'x'), 404)
    realtime.delete_stage(arn=stage)
    return pair


def read_back(team, channel, key, pair):
    """The console and the reference page show what the SDK stored before the restart."""
    with Reference(team) as reference:
        sent = reference.rest('ivs', 'GetChannel', 'POST', '/GetChannel', body={'arn': channel['arn']})
        assert (sent['channel']['name'], sent['channel']['type'], sent['channel']['tags']) == ('e2e-live', 'STANDARD', {'team': 'a'}), sent
        sent = reference.rest('ivs', 'GetPlaybackKeyPair', 'POST', '/GetPlaybackKeyPair', body={'arn': pair['arn']})
        assert sent['keyPair'] == pair, sent
        with reference.console('Amazon Interactive Video Service') as page:
            page.get_by_role('radio', name='e2e-live', exact=True).check()
            row = page.get_by_role('row').filter(has=page.get_by_role('radio', name='e2e-live', exact=True))
            expect(row).to_contain_text('STANDARD')
            expect(page.get_by_text('Stream state: offline (ChannelNotBroadcasting)', exact=True)).to_be_visible()
            expect(page.get_by_text(key['arn'].rpartition('/')[2])).to_be_visible()
            page.get_by_role('tab', name='Playback key pairs', exact=True).click()
            page.get_by_role('link', name='e2e-viewer', exact=True).click()
            expect(page.get_by_text(pair['fingerprint'], exact=True)).to_be_visible()


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('ivs')
            recording = sdk.create_recording_configuration(destinationConfiguration={'s3': {'bucketName': 'e2e-recordings'}})['recordingConfiguration']['arn']
            created = sdk.create_channel(name='e2e-live', recordingConfigurationArn=recording, tags={'team': 'a'})
            channel, key = created['channel'], created['streamKey']
            assert channel['type'] == 'STANDARD' and channel['latencyMode'] == 'LOW' and 'playbackUrl' not in channel, channel
            assert re.fullmatch(r'sk_us-east-1_[A-Za-z0-9]{36}', key['value']), key
            refused('ServiceQuotaExceededException', lambda: sdk.create_stream_key(channelArn=channel['arn']), 402)
            refused('ChannelNotBroadcasting', lambda: sdk.get_stream(channelArn=channel['arn']), 404)
            refused('ChannelNotBroadcasting', lambda: sdk.stop_stream(channelArn=channel['arn']), 404)
            refused('ValidationException', lambda: sdk.put_metadata(channelArn=channel['arn'], metadata='x' * 1025), 400)
            refused('ConflictException', lambda: sdk.delete_recording_configuration(arn=recording), 409)
            refused('ValidationException', lambda: sdk.create_channel(tags={'aws:reserved': 'x'}), 400)
            other = team.client('ivs', region='ap-northeast-1')
            refused('ResourceNotFoundException', lambda: other.get_channel(arn=channel['arn']), 404)
            pair = playback_keys(team, channel['arn'])
            team.stop()
            team.start()
            sdk = team.client('ivs')
            assert sdk.get_playback_key_pair(arn=pair['arn'])['keyPair'] == pair
            read_back(team, channel, key, pair)
            for item in sdk.list_playback_key_pairs()['keyPairs']:
                sdk.delete_playback_key_pair(arn=item['arn'])
            assert sdk.list_playback_key_pairs()['keyPairs'] == []
            assert sdk.get_stream_key(arn=key['arn'])['streamKey']['value'] == key['value']
            sdk.delete_stream_key(arn=key['arn'])
            renewed = sdk.create_stream_key(channelArn=channel['arn'])['streamKey']
            assert renewed['value'] != key['value']
            updated = sdk.update_channel(arn=channel['arn'], recordingConfigurationArn='', type='ADVANCED_HD')['channel']
            assert updated['preset'] == 'HIGHER_BANDWIDTH_DELIVERY' and updated['recordingConfigurationArn'] == '', updated
            sdk.delete_recording_configuration(arn=recording)
            sdk.delete_channel(arn=channel['arn'])
            refused('ResourceNotFoundException', lambda: sdk.get_stream_key(arn=renewed['arn']), 404)
            assert sdk.list_channels()['channels'] == []
        finally:
            team.stop()
    print('IVS channel, stream key, playback key and tag lifecycle, offline stream answers, quota and reference conflicts, '
          'restart, Region isolation, console, API reference and cleanup passed.')


if __name__ == '__main__':
    main()
