"""Drive AWS Elemental MediaTailor playback sessions against the built simulator.

Stores HLS manifests in the simulator's S3 store with boto3, creates a
playback configuration whose content source is that bucket, plays it through
the returned HLS endpoint prefix (server-side session) and the session
initialization prefix (client-side session), checks the deterministic local
rewrite with and without ad marker passthrough, refuses an origin outside the
simulator, restarts the process, checks that a second team sees nothing and
cleans up. No AWS account or network is used: the ad decision server is never
contacted and no ad is inserted.
"""
import json
import tempfile
import urllib.error
import urllib.request

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

MAIN = """#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=800000
low/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2400000
high/index.m3u8
"""
LOW = """#EXTM3U
#EXT-X-TARGETDURATION:6
#EXTINF:6.0,
seg0.ts
#EXT-X-CUE-OUT:30
#EXTINF:6.0,
seg1.ts
#EXT-X-CUE-IN
#EXTINF:6.0,
seg2.ts
#EXT-X-ENDLIST
"""
HIGH = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nh0.ts\n#EXT-X-ENDLIST\n"
ORIGIN = 'https://media-origin.s3.us-east-1.amazonaws.com/vod/'


def play(team, method, path, body=None, token=None):
    """Send one playback request with the mediatailor routing header."""
    data = None if body is None else json.dumps(body).encode()
    headers = {'X-Simulator-Token': token or team.token, 'X-Simulator-Service': 'mediatailor', 'X-Simulator-Region': 'us-east-1'}
    if data is not None:
        headers['Content-Type'] = 'application/json'
    request = urllib.request.Request(team.endpoint + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.status, response.read().decode()
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode()


def uris(playlist):
    return [line for line in playlist.splitlines() if line and not line.startswith('#')]


def main():
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            s3 = team.client('s3', config=Config(request_checksum_calculation='when_required', response_checksum_validation='when_required'))
            s3.create_bucket(Bucket='media-origin')
            for key, body in {'vod/main.m3u8': MAIN, 'vod/low/index.m3u8': LOW, 'vod/high/index.m3u8': HIGH}.items():
                s3.put_object(Bucket='media-origin', Key=key, Body=body.encode())
            mt = team.client('mediatailor')
            config = mt.put_playback_configuration(Name='vod', VideoContentSourceUrl=ORIGIN, AdDecisionServerUrl='https://ads.example.com/vast',
                                                   Tags={'team': 'a'})
            prefix = config['HlsConfiguration']['ManifestEndpointPrefix']
            assert prefix.startswith('/_simulator/providers/aws/v1/master/') and prefix.endswith('/vod/'), config
            assert config['SessionInitializationEndpointPrefix'].startswith('/_simulator/providers/aws/v1/session/'), config
            assert 'ManifestEndpointPrefix' not in config.get('DashConfiguration', {}), config

            # Server-side session: the multivariant playlist points at session manifests.
            status, master = play(team, 'GET', prefix + 'main.m3u8')
            assert status == 200, (status, master)
            variants = uris(master)
            assert len(variants) == 2 and all('/v1/manifest/' in v for v in variants), master
            status, low = play(team, 'GET', variants[0])
            assert status == 200, (status, low)
            assert uris(low) == [ORIGIN + 'low/seg0.ts', ORIGIN + 'low/seg1.ts', ORIGIN + 'low/seg2.ts'], low
            assert 'CUE' not in low, low

            # Ad marker passthrough keeps the markers; the content stays.
            mt.put_playback_configuration(Name='vod', ManifestProcessingRules={'AdMarkerPassthrough': {'Enabled': True}})
            status, kept = play(team, 'GET', variants[0])
            assert status == 200 and '#EXT-X-CUE-OUT:30' in kept and '#EXT-X-CUE-IN' in kept, kept

            # Client-side session.
            status, text = play(team, 'POST', config['SessionInitializationEndpointPrefix'] + 'main.m3u8', {'reportingMode': 'client'})
            assert status == 200, (status, text)
            session = json.loads(text)
            status, tracking = play(team, 'GET', session['trackingUrl'])
            assert status == 200 and json.loads(tracking) == {'avails': []}, tracking
            status, refused = play(team, 'POST', config['SessionInitializationEndpointPrefix'] + 'main.m3u8', {'adsParams': {'deviceType': 'ipad'}})
            assert status == 400, (status, refused)

            # An origin outside the simulator is never contacted.
            mt.put_playback_configuration(Name='remote', VideoContentSourceUrl='https://origin.example.com/vod/')
            status, text = play(team, 'GET', prefix.replace('/vod/', '/remote/') + 'main.m3u8')
            assert status == 502, (status, text)
            try:
                mt.tag_resource(ResourceArn=config['PlaybackConfigurationArn'], Tags={'aws:team': 'b'})
                raise AssertionError('reserved tag accepted')
            except ClientError as error:
                assert error.response['Error']['Code'] == 'BadRequestException', error.response

            # Sessions and configurations survive a restart.
            team.stop()
            team.start()
            mt = team.client('mediatailor')
            status, text = play(team, 'GET', variants[1])
            assert status == 200 and ORIGIN + 'high/h0.ts' in text, (status, text)

            # The second team has its own database: the same path is unknown there.
            status, text = play(other, 'GET', prefix + 'main.m3u8')
            assert status == 404, (status, text)
            assert other.client('mediatailor').list_playback_configurations()['Items'] == []

            # Deleting the configuration ends its sessions.
            mt.delete_playback_configuration(Name='vod')
            mt.delete_playback_configuration(Name='remote')
            status, text = play(team, 'GET', variants[1])
            assert status == 404, (status, text)
            s3 = team.client('s3', config=Config(request_checksum_calculation='when_required', response_checksum_validation='when_required'))
            for key in ('vod/main.m3u8', 'vod/low/index.m3u8', 'vod/high/index.m3u8'):
                s3.delete_object(Bucket='media-origin', Key=key)
            s3.delete_bucket(Bucket='media-origin')
            assert mt.list_playback_configurations()['Items'] == []
        finally:
            team.stop()
            other.stop()
    print('MediaTailor playback sessions workflow passed')


if __name__ == '__main__':
    main()
