"""Drive IVS channels and stream keys through the built simulator with the pinned boto3, across a restart.

Run by hand: python3 -B test/e2e/ivs_channels.py (needs dist/tenkacloud-simulator).
No CI step runs this script; aws_catalog_fixtures.py (make e2e) covers the same operations with the ivs fixture.
"""
import re
import tempfile

from aws_catalog import Team, refused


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
            team.stop()
            team.start()
            sdk = team.client('ivs')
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
    print('IVS channel and stream key lifecycle, offline stream answers, quota and reference conflicts, restart, Region isolation and cleanup passed.')


if __name__ == '__main__':
    main()
