"""Send HLS to an AWS Elemental MediaPackage channel with FFmpeg and play it from an origin endpoint.

FFmpeg encodes a synthetic picture and tone in two bitrates and PUTs them to
the ingest URL of the channel as a participant who may only ingest; FFmpeg and
ffprobe play the endpoint URL as a participant who may only watch. The script
checks the refusals, a restart, a running live stream, the same stream sent
again, time shifting and that deleting the channel deletes its media. Run by hand:

    python -B test/e2e/mediapackage_hls.py   (needs dist/tenkacloud-simulator, ffmpeg and ffprobe)
"""
import json
import sqlite3
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

from aws_catalog import Team

SECONDS, RATE = 12, 25


def fetch(url, token=None, method='GET', body=None, headers=None):
    request = urllib.request.Request(url, method=method, data=body, headers={**({'X-Simulator-Token': token} if token else {}), **(headers or {})})
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            return response.status, response.read(), response.headers
    except urllib.error.HTTPError as error:
        return error.code, error.read(), error.headers


def encoder(url, token, *extra, audio=('v:0,a:0 v:1,a:1', ('-map', '1:a', '-map', '1:a')), live=False):
    streams, maps = audio
    return subprocess.Popen(
        ['ffmpeg', '-nostdin', '-loglevel', 'error', *(['-re'] if live else []), '-f', 'lavfi', '-i', f'testsrc=size=320x180:rate={RATE}',
         *(['-re'] if live else []), '-f', 'lavfi', '-i', 'sine=frequency=440:sample_rate=48000', '-t', str(SECONDS),
         '-map', '0:v', '-map', '0:v', *maps, '-c:v', 'libx264', '-preset', 'ultrafast', '-pix_fmt', 'yuv420p', '-g', str(2 * RATE), '-sc_threshold', '0',
         '-b:v:0', '400k', '-maxrate:v:0', '400k', '-bufsize:v:0', '400k', '-b:v:1', '150k', '-maxrate:v:1', '150k', '-bufsize:v:1', '150k', '-s:v:1', '160x90', '-c:a', 'aac', '-b:a', '64k',
         '-f', 'hls', '-method', 'PUT', '-headers', f'X-Simulator-Token: {token}\r\n', '-hls_time', '2', '-hls_list_size', '5', *extra,
         '-master_pl_name', 'channel.m3u8', '-var_stream_map', streams, '-hls_segment_filename', url + '_%v_%05d.ts', url + '_%v.m3u8'],
        stderr=subprocess.PIPE, text=True)


def finish(process):
    _, errors = process.communicate(timeout=120)
    assert process.returncode == 0 and not errors, errors


def ended(url, token):
    """Wait for the end of the stream: FFmpeg leaves without waiting for the answer to its last playlists."""
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        names = [line for line in fetch(url, token)[1].decode().splitlines() if line and line[0] != '#']
        if names and all(fetch(url.rsplit('/', 1)[0] + '/' + name, token)[1].endswith(b'#EXT-X-ENDLIST\n') for name in names):
            return
        time.sleep(0.1)
    raise AssertionError('the stream did not end')


def play(url, token, *extra):
    """Decode a presentation and return the number of frames of its first video."""
    out = subprocess.run(['ffmpeg', '-nostdin', '-loglevel', 'error', '-progress', '-', '-headers', f'X-Simulator-Token: {token}\r\n', *extra, '-i', url, '-map', '0:v:0', '-map', '0:a:0', '-f', 'null', '-'],
                         capture_output=True, text=True, timeout=90)
    # The sound of a run ends some samples after its picture and overlaps the next run.
    errors = [line for line in out.stderr.splitlines() if line and 'non monotonically increasing dts' not in line]
    assert out.returncode == 0 and not errors, errors
    return int([line for line in out.stdout.splitlines() if line.startswith('frame=')][-1][6:])


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-mp-hls-') as directory:
        team = Team(directory)
        team.start()
        try:
            api = team.client('mediapackage')
            channel = api.create_channel(Id='news')
            ingest = channel['HlsIngest']['IngestEndpoints'][0]
            assert set(ingest) == {'Id', 'Url'} and ingest['Url'].endswith('/channel'), 'no credential may be returned'
            assert api.describe_channel(Id='news')['HlsIngest'] == channel['HlsIngest'] == api.list_channels()['Channels'][0]['HlsIngest']
            endpoint = api.create_origin_endpoint(Id='web', ChannelId='news', StartoverWindowSeconds=600, HlsPackage={
                'PlaylistWindowSeconds': 60, 'SegmentDurationSeconds': 2, 'ProgramDateTimeIntervalSeconds': 4, 'StreamSelection': {'StreamOrder': 'VIDEO_BITRATE_ASCENDING'}})

            def token_of(name):
                return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']

            def participant(name, action, resource):
                team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': action, 'Resource': resource}]})
                return token_of(name)
            sender = participant('sender', 'mediapackage:RotateIngestEndpointCredentials', channel['Arn'])
            viewer = participant('viewer', 'mediapackage:DescribeOriginEndpoint', endpoint['Arn'])
            segment = b'\x47' + bytes(187)
            for token, status in ((None, 401), ('0' * 64, 401), (viewer, 403)):
                assert fetch(ingest['Url'] + '_x.ts', token, 'PUT', segment)[0] == status
            for token, status in ((None, 401), ('0' * 64, 401), (sender, 403), (viewer, 404)):
                assert fetch(endpoint['Url'], token)[0] == status

            finish(encoder(ingest['Url'], sender))
            ended(endpoint['Url'], viewer)
            status, master, headers = fetch(endpoint['Url'], viewer)
            assert status == 200 and headers['Content-Type'] == 'application/vnd.apple.mpegurl', (status, master)
            assert master.index(b'160x90') < master.index(b'320x180'), master
            assert play(endpoint['Url'], viewer) == SECONDS * RATE
            probe = json.loads(subprocess.run(['ffprobe', '-loglevel', 'error', '-headers', f'X-Simulator-Token: {viewer}\r\n', '-show_streams', '-show_programs', '-of', 'json', endpoint['Url']],
                                              capture_output=True, text=True, timeout=60, check=True).stdout)
            assert len(probe['programs']) == 2 and {s['codec_name'] for s in probe['streams']} == {'h264', 'aac'}, probe['programs']

            team.stop()
            team.start()
            api, sender, viewer = team.client('mediapackage'), token_of('sender'), token_of('viewer')
            assert api.describe_origin_endpoint(Id='web')['Url'] == endpoint['Url']
            assert fetch(endpoint['Url'], viewer)[1] == master and play(endpoint['Url'], viewer) == SECONDS * RATE

            # The same encoder again, live: the player follows the running stream.
            running = encoder(ingest['Url'], sender, '-hls_flags', 'omit_endlist', live=True)
            media = endpoint['Url'].replace('index.m3u8', 'index_1.m3u8')
            deadline = time.monotonic() + 30
            while b'#EXT-X-DISCONTINUITY\n' not in fetch(media, viewer)[1] and time.monotonic() < deadline:
                time.sleep(0.2)
            text = fetch(media, viewer)[1].decode()
            assert '#EXT-X-DISCONTINUITY\n' in text and 'ENDLIST' not in text, text
            assert play(endpoint['Url'], viewer, '-t', '4') >= 4 * RATE
            finish(running)
            times = [line.split(':', 1)[1] for line in text.splitlines() if line.startswith('#EXT-X-PROGRAM-DATE-TIME')]
            status, shifted, _ = fetch(f'{media}?start={times[0]}&end={times[1]}', viewer)
            assert status == 200 and shifted.count(b'#EXTINF') == 2 and shifted.endswith(b'#EXT-X-ENDLIST\n'), shifted
            assert play(f'{endpoint["Url"]}?start={times[0]}&end={times[1]}', viewer) == 4 * RATE

            # The same files a third time, to their end: nothing is taken for a repeated request.
            finish(encoder(ingest['Url'], sender))
            ended(endpoint['Url'], viewer)
            text, count = fetch(media, viewer)[1].decode(), SECONDS // 2
            assert text.count('#EXTINF') == 3 * count and text.count('#EXT-X-DISCONTINUITY\n') == 2, text
            runs = [fetch(media.replace('.m3u8', f'_{1 + run * count}.ts'), viewer)[1] for run in range(3)]
            assert runs[0] == runs[1] == runs[2] and len(runs[0]) > 188, 'FFmpeg did not repeat its files'
            assert play(endpoint['Url'], viewer) == 3 * SECONDS * RATE

            # Audio as a rendition of its own needs an endpoint that says so.
            sound = api.create_channel(Id='sound')['HlsIngest']['IngestEndpoints'][0]['Url']
            grouped = api.create_origin_endpoint(Id='sound', ChannelId='sound', HlsPackage={})['Url']
            finish(encoder(sound, team.token, audio=('a:0,agroup:sound,default:yes v:0,agroup:sound v:1,agroup:sound', ('-map', '1:a'))))
            status, reason, _ = fetch(grouped, team.token)
            assert status == 501 and b'UseAudioRenditionGroup' in reason, reason
            api.update_origin_endpoint(Id='sound', HlsPackage={'UseAudioRenditionGroup': True})
            ended(grouped, team.token)
            assert play(grouped, team.token) == SECONDS * RATE

            for package, word in (({'DashPackage': {}}, b'DASH'), ({'HlsPackage': {'IncludeIframeOnlyStream': True}}, b'I-frame'), ({'HlsPackage': {'SegmentDurationSeconds': 6}}, b'SegmentDuration')):
                api.update_origin_endpoint(Id='web', **package)
                status, reason, _ = fetch(endpoint['Url'], viewer)
                assert status == 501 and word in reason, reason
            for name, body in (('_x.m4s', b''), ('_x.ts', b'not a transport stream'), ('.m3u8', b'#EXTM3U\n#EXT-X-TARGETDURATION:2\n')):
                assert fetch(ingest['Url'] + name, sender, 'PUT', body)[0] in (400, 422)

            for name in ('web', 'sound'):
                api.delete_origin_endpoint(Id=name)
            assert fetch(endpoint['Url'], viewer)[0] == 404
            api.delete_channel(Id='sound')
            api.delete_channel(Id='news')
            api.create_channel(Id='news')
            assert fetch(ingest['Url'] + '_x.ts', sender, 'PUT', segment)[0] == 404, 'a new channel has another URL'
        finally:
            if team.process is not None:
                team.stop()
        with sqlite3.connect(team.database) as state:
            for table in ('segments', 'playlists'):
                assert state.execute(f'SELECT count(*) FROM aws_mediapackage_{table}').fetchone() == (0,), table
    print('MediaPackage HLS: FFmpeg ingest, playback, IAM, refusals, restart, live, time shift, audio group and deletion passed.')


if __name__ == '__main__':
    main()
