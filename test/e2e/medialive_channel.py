"""Run AWS Elemental MediaLive channels: Dolby audio passes through from Amazon S3 or MediaPackage to HLS in Amazon S3.

FFmpeg makes the source, a transport stream with a picture, English Dolby
Digital and French Dolby Digital Plus. The script starts and stops channels
with boto3, compares every audio frame of the output with the source, plays
the output with FFmpeg, switches inputs with the schedule, reads HLS with a
standard channel and from a live MediaPackage endpoint, and checks alerts,
refusals, permissions, a killed simulator, another team and deletion. Run by
hand:

    python -B test/e2e/medialive_channel.py   (needs dist/tenkacloud-simulator, ffmpeg and ffprobe)
"""
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import time

from botocore.exceptions import ClientError

from aws_catalog import Team, refused

ACCOUNT, TRUST = '000000000000', {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'medialive.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}


def source(folder, name, seconds, tones):
    """A transport stream, and the bytes of each of its audio streams."""
    file = folder / (name + '.ts')
    subprocess.run(['ffmpeg', '-nostdin', '-loglevel', 'error', '-f', 'lavfi', '-i', 'testsrc=size=160x90:rate=10',
                    *(a for tone in tones for a in ('-f', 'lavfi', '-i', f'sine=frequency={tone}:sample_rate=48000')), '-t', str(seconds),
                    '-map', '0:v', '-map', '1:a', '-map', '2:a', '-c:v', 'libx264', '-preset', 'ultrafast', '-pix_fmt', 'yuv420p', '-g', '20', '-sc_threshold', '0', '-b:v', '80k',
                    '-c:a:0', 'ac3', '-b:a:0', '192k', '-c:a:1', 'eac3', '-b:a:1', '128k', '-metadata:s:a:0', 'language=eng', '-metadata:s:a:1', 'language=fra', str(file)], check=True)
    audio = [subprocess.run(['ffmpeg', '-nostdin', '-loglevel', 'error', '-i', str(file), '-map', f'0:a:{i}', '-c', 'copy', '-f', kind, '-'],
                            check=True, capture_output=True).stdout for i, kind in enumerate(('ac3', 'eac3'))]
    return file.read_bytes(), audio


def encoder(group=None, **changes):
    def audio(name, selector, language):
        return {'Name': name, 'AudioSelectorName': selector, 'LanguageCodeControl': 'FOLLOW_INPUT', 'LanguageCode': language,
                'CodecSettings': {'PassThroughSettings': {}}}

    def output(name, kind):
        return {'OutputName': name, 'AudioDescriptionNames': [name], 'OutputSettings': {'HlsOutputSettings': {'NameModifier': '-' + name, 'HlsSettings': {
            'AudioOnlyHlsSettings': {'AudioTrackType': kind, 'AudioGroupId': 'dolby', 'SegmentType': 'AAC'}}}}}
    return {'TimecodeConfig': {'Source': 'SYSTEMCLOCK'}, 'VideoDescriptions': [], 'AudioDescriptions': [audio('english', 'en', 'eng'), audio('french', 'fr', 'fra')],
            'OutputGroups': [{'Name': 'hls', 'OutputGroupSettings': {'HlsGroupSettings': {
                'Destination': {'DestinationRefId': 'store'}, 'InputLossAction': 'PAUSE_OUTPUT', 'SegmentLength': 2, 'Mode': 'VOD', 'ProgramDateTime': 'INCLUDE',
                'ProgramDateTimePeriod': 0, 'ProgramDateTimeClock': 'SYSTEM_CLOCK', 'HlsCdnSettings': {'HlsS3Settings': {}}, **(group or {})}},
                'Outputs': [output('english', 'AUDIO_ONLY_VARIANT_STREAM'), output('french', 'ALTERNATE_AUDIO_AUTO_SELECT')]}], **changes}


SELECTORS = [{'Name': 'en', 'SelectorSettings': {'AudioLanguageSelection': {'LanguageCode': 'eng'}}},
             {'Name': 'fr', 'SelectorSettings': {'AudioTrackSelection': {'Tracks': [{'Track': 2}]}}}]


def attach(name, record, **settings):
    return {'InputId': record['Id'], 'InputAttachmentName': name, 'InputSettings': {'AudioSelectors': SELECTORS, **settings}}


def switch(name, start, attachment):
    return {'ActionName': name, 'ScheduleActionStartSettings': start, 'ScheduleActionSettings': {'InputSwitchSettings': {'InputAttachmentNameReference': attachment}}}


NOW = {'ImmediateModeScheduleActionStartSettings': {}}


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-live-') as directory, tempfile.TemporaryDirectory(prefix='tcsim-live-other-') as other_directory:
        folder = Path(directory)
        show, shows = source(folder, 'show', 9, (440, 880))
        filler, fillers = source(folder, 'filler', 4, (220, 330))
        team, other = Team(directory), Team(other_directory)
        team.start()
        other.start()
        try:
            live, s3, iam = team.client('medialive'), team.client('s3'), team.client('iam')
            for bucket in ('sources', 'viewers'):
                s3.create_bucket(Bucket=bucket)
            s3.put_object(Bucket='sources', Key='show.ts', Body=show)
            s3.put_object(Bucket='sources', Key='filler.ts', Body=filler)
            role = iam.create_role(RoleName='channel', AssumeRolePolicyDocument=json.dumps(TRUST))['Role']['Arn']

            def allow(*actions):
                iam.put_role_policy(RoleName='channel', PolicyName='media', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                    {'Effect': 'Allow', 'Action': list(actions), 'Resource': 'arn:aws:s3:::*'}]}))
            allow('s3:GetObject', 's3:PutObject', 's3:DeleteObject')
            inputs = {name: live.create_input(Name=name, Type='TS_FILE', Sources=[{'Url': f's3ssl://sources/{name}.ts'}])['Input'] for name in ('show', 'filler', 'missing')}

            def channel(name, attachments, settings, pipelines=('',)):
                return live.create_channel(Name=name, ChannelClass='STANDARD' if len(pipelines) == 2 else 'SINGLE_PIPELINE', RoleArn=role, InputAttachments=attachments,
                                           EncoderSettings=settings, Destinations=[{'Id': 'store', 'Settings': [{'Url': f's3ssl://viewers/{name}{p}/index'} for p in pipelines]}])['Channel']['Id']

            def until(check, seconds=40):
                deadline = time.monotonic() + seconds
                while not (found := check()):
                    assert time.monotonic() < deadline, 'timed out'
                    time.sleep(0.2)
                return found

            def wait(identifier, state):
                return until(lambda: (found := live.describe_channel(ChannelId=identifier))['State'] == state and found)

            def ended(identifier, pipelines='0'):
                """Wait until the input of every pipeline has ended: the only alert is that the output is paused."""
                want = [('Output Group is Paused', 'SET', pipeline) for pipeline in pipelines]
                until(lambda: sorted((a['AlertType'], a['State'], a['PipelineId']) for a in live.list_alerts(ChannelId=identifier, StateFilter='SET')['Alerts']) == want)

            def files(name):
                return {item['Key'].rsplit('/', 1)[1]: s3.get_object(Bucket='viewers', Key=item['Key'])['Body'].read()
                        for item in s3.list_objects_v2(Bucket='viewers', Prefix=name + '/').get('Contents', [])}

            def frames(stored, output):
                """The frames that the playlist of an output lists, without the ID3 tag of each segment."""
                names = [line for line in stored[f'index-{output}.m3u8'].decode().splitlines() if line and line[0] != '#']
                assert all(stored[name].startswith(b'ID3') for name in names), names
                return b''.join(stored[name][73:] for name in names)

            def play(name, stored):
                target = folder / name
                target.mkdir()
                for file, data in stored.items():
                    (target / file).write_bytes(data)
                probe = json.loads(subprocess.run(['ffprobe', '-loglevel', 'error', '-show_streams', '-show_programs', '-of', 'json', str(target / 'index.m3u8')],
                                                  check=True, capture_output=True, text=True).stdout)
                decoded = subprocess.run(['ffmpeg', '-nostdin', '-loglevel', 'error', '-i', str(target / 'index.m3u8'), '-map', '0:a:0', '-f', 's16le', '-ac', '1', '-'],
                                         check=True, capture_output=True)
                assert not decoded.stderr, decoded.stderr
                return probe, len(decoded.stdout) / 2 / 48000

            # One file, from start to end: every frame of the source arrives unchanged.
            first = channel('first', [attach('show', inputs['show'])], encoder())
            started = live.start_channel(ChannelId=first)
            assert started['State'] == 'STARTING' and started['PipelinesRunningCount'] == 0, started
            for call in (lambda: live.start_channel(ChannelId=first), lambda: live.delete_channel(ChannelId=first), lambda: live.update_channel(ChannelId=first, Name='x'),
                         lambda: live.update_input(InputId=inputs['show']['Id'], Name='x')):
                refused('ConflictException', call, 409)
            running = wait(first, 'RUNNING')
            assert running['PipelinesRunningCount'] == 1 and running['PipelineDetails'] == [{'PipelineId': '0', 'ActiveInputAttachmentName': 'show'}], running
            ended(first)
            assert b'EVENT' in files('first')['index-english.m3u8']
            assert live.stop_channel(ChannelId=first)['State'] == 'STOPPING'
            assert wait(first, 'IDLE')['PipelinesRunningCount'] == 0
            assert live.list_alerts(ChannelId=first, StateFilter='SET')['Alerts'] == [] and live.list_alerts(ChannelId=first)['Alerts'][0]['State'] == 'CLEARED'
            alert, = live.list_alerts(ChannelId=first)['Alerts']
            assert alert['SetTimestamp'] < alert['ClearedTimestamp'], alert
            stored = files('first')
            assert frames(stored, 'english') == shows[0] and frames(stored, 'french') == shows[1]
            assert b'#EXT-X-PLAYLIST-TYPE:VOD\n' in stored['index-english.m3u8'] and stored['index-english.m3u8'].endswith(b'#EXT-X-ENDLIST\n')
            assert b'LANGUAGE="fra"' in stored['index.m3u8'] and b'CODECS="ac-3,ec-3",AUDIO="dolby"' in stored['index.m3u8'], stored['index.m3u8']
            probe, seconds = play('first', stored)
            assert {stream['codec_name'] for stream in probe['streams']} == {'ac3', 'eac3'} and abs(seconds - 9) < 0.1, (probe, seconds)
            refused('ConflictException', lambda: live.stop_channel(ChannelId=first), 409)

            # The schedule: an immediate switch, a follow switch, and a live playlist that forgets.
            again = live.create_input(Name='again', Type='TS_FILE', Sources=[{'Url': 's3ssl://sources/show.ts'}])['Input']
            second = channel('second', [attach('show', again),
                                        attach('filler', inputs['filler'], SourceEndBehavior='CONTINUE')],
                             encoder({'Mode': 'LIVE', 'SegmentLength': 1, 'IndexNSegments': 3, 'KeepSegments': 5}))
            live.start_channel(ChannelId=second)
            wait(second, 'RUNNING')
            time.sleep(3)
            live.batch_update_schedule(ChannelId=second, Creates={'ScheduleActions': [switch('break', NOW, 'filler'),
                                       switch('back', {'FollowModeScheduleActionStartSettings': {'ReferenceActionName': 'break', 'FollowPoint': 'END'}}, 'show')]})
            pause = {'ActionName': 'pause', 'ScheduleActionStartSettings': NOW, 'ScheduleActionSettings': {'PauseStateSettings': {'Pipelines': [{'PipelineId': 'PIPELINE_0'}]}}}
            refused('UnprocessableEntityException', lambda: live.batch_update_schedule(ChannelId=second, Creates={'ScheduleActions': [pause]}), 422)

            def active(action, attachment):
                return until(lambda: {'PipelineId': '0', 'ActiveInputSwitchActionName': action, 'ActiveInputAttachmentName': attachment} in live.describe_channel(ChannelId=second)['PipelineDetails'])
            active('break', 'filler')
            active('back', 'show')
            time.sleep(3)
            refused('UnprocessableEntityException', lambda: live.batch_update_schedule(ChannelId=second, Deletes={'ActionNames': ['back']}), 422)
            refused('BadRequestException', lambda: live.delete_schedule(ChannelId=second), 400)

            # A killed simulator: the channel recovers on the switch that is due, not on the follow switch.
            team.process.kill()
            team.process.wait()
            team.start()
            live, s3, iam = team.client('medialive'), team.client('s3'), team.client('iam')
            active('break', 'filler')
            wait(second, 'RUNNING')
            active('back', 'show')
            time.sleep(4)
            live.stop_channel(ChannelId=second)
            wait(second, 'IDLE')
            stored = files('second')
            listed = [line for line in stored['index-english.m3u8'].decode().splitlines() if line[0] != '#']
            last = int(listed[-1][-9:-4])
            assert listed == [f'index-english_{n:05d}.ac3' for n in range(last - 2, last + 1)] and 'index-english_00001.ac3' not in stored, sorted(stored)
            assert frames(stored, 'english') in shows[0], 'the last segments are from the show, which came back'
            live.delete_schedule(ChannelId=second)

            # HLS in Amazon S3 with two pipelines.
            (folder / 'vod').mkdir()
            subprocess.run(['ffmpeg', '-nostdin', '-loglevel', 'error', '-i', str(folder / 'show.ts'), '-map', '0', '-c', 'copy', '-f', 'hls', '-hls_time', '2', '-hls_list_size', '0',
                            '-hls_segment_filename', str(folder / 'vod' / 's%d.ts'), str(folder / 'vod' / 'list.m3u8')], check=True)
            for file in (folder / 'vod').iterdir():
                s3.put_object(Bucket='sources', Key='vod/' + file.name, Body=file.read_bytes())
            vod = live.create_input(Name='vod', Type='URL_PULL', Sources=[{'Url': 's3ssl://sources/vod/list.m3u8'}] * 2)['Input']
            third = channel('third', [attach('vod', vod)], encoder({'Mode': 'LIVE'}), ('-a', '-b'))
            live.start_channel(ChannelId=third)
            assert wait(third, 'RUNNING')['PipelinesRunningCount'] == 2
            ended(third, '01')
            live.stop_channel(ChannelId=third)
            wait(third, 'IDLE')
            for name in ('third-a', 'third-b'):
                stored = files(name)
                assert frames(stored, 'english') == shows[0] and frames(stored, 'french') == shows[1], name

            # A live MediaPackage endpoint: FFmpeg sends the stream, MediaLive follows it.
            package = team.client('mediapackage')
            ingest = package.create_channel(Id='news')['HlsIngest']['IngestEndpoints'][0]['Url']
            endpoint = package.create_origin_endpoint(Id='web', ChannelId='news', HlsPackage={'SegmentDurationSeconds': 2, 'PlaylistWindowSeconds': 60})
            pull = live.create_input(Name='pull', Type='URL_PULL', Sources=[{'Url': endpoint['Url']}])['Input']
            fourth = channel('fourth', [attach('live', pull, NetworkInputSettings={'HlsInputSettings': {'BufferSegments': 3}})], encoder())
            sending = subprocess.Popen(['ffmpeg', '-nostdin', '-loglevel', 'error', '-re', '-stream_loop', '2', '-i', str(folder / 'show.ts'), '-map', '0', '-c', 'copy',
                                        '-f', 'hls', '-method', 'PUT', '-headers', f'X-Simulator-Token: {team.token}\r\n', '-hls_time', '2', '-hls_list_size', '5', '-master_pl_name', 'channel.m3u8',
                                        '-var_stream_map', 'v:0,a:0,a:1', '-hls_segment_filename', ingest + '_%v_%05d.ts', ingest + '_%v.m3u8'], stderr=subprocess.PIPE, text=True)
            try:
                time.sleep(9)
                live.start_channel(ChannelId=fourth)
                wait(fourth, 'IDLE')
                alert, = live.list_alerts(ChannelId=fourth)['Alerts']
                assert alert['AlertType'] == 'HTTP Get Failed' and 'mediapackage:DescribeOriginEndpoint' in alert['Message'], alert
                iam.put_role_policy(RoleName='channel', PolicyName='origin', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                    {'Effect': 'Allow', 'Action': 'mediapackage:DescribeOriginEndpoint', 'Resource': endpoint['Arn']}]}))
                live.start_channel(ChannelId=fourth)
                wait(fourth, 'RUNNING')
                _, errors = sending.communicate(timeout=60)
                assert sending.returncode == 0 and not errors, errors
            finally:
                if sending.poll() is None:
                    sending.terminate()
                    sending.wait()
            ended(fourth)
            live.stop_channel(ChannelId=fourth)
            wait(fourth, 'IDLE')
            stored = files('fourth')
            got = frames(stored, 'english')
            assert (shows[0] * 3).endswith(got) and len(got) > 2 * len(shows[0]) and b'DISCONTINUITY' not in stored['index-english.m3u8'], (len(got), len(shows[0]))
            play('fourth', stored)

            # What cannot work says why.
            allow('s3:PutObject')
            live.start_channel(ChannelId=first)
            assert wait(first, 'IDLE')['PipelinesRunningCount'] == 0
            alert, = live.list_alerts(ChannelId=first)['Alerts']  # The alert of the last run has gone.
            assert alert['AlertType'] == 'Input Resource is Inaccessible' and 's3:GetObject' in alert['Message'] and alert['State'] == 'SET', alert
            allow('s3:GetObject')
            live.start_channel(ChannelId=first)
            wait(first, 'RUNNING')
            time.sleep(5)
            assert [a['AlertType'] for a in live.list_alerts(ChannelId=first)['Alerts']] == ['Failed to Write to Output']
            allow('s3:GetObject', 's3:PutObject', 's3:DeleteObject')
            until(lambda: [a['State'] for a in live.list_alerts(ChannelId=first)['Alerts'] if a['AlertType'] == 'Failed to Write to Output'] == ['CLEARED'])
            live.stop_channel(ChannelId=first)
            wait(first, 'IDLE')
            aac = encoder()
            aac['AudioDescriptions'][0]['CodecSettings'] = {'AacSettings': {}}
            for name, settings, part in (('aac', aac, 'AacSettings'), ('emit', encoder({'InputLossAction': 'EMIT_OUTPUT'}), 'InputLossAction'), ('key', encoder({'EncryptionType': 'AES128'}), 'EncryptionType')):
                bad = channel(name, [], settings)
                # "If you do not specify this on an update call but the role was previously set that role will be removed."
                changed = live.update_channel(ChannelId=bad, InputAttachments=[attach('missing', inputs['missing'])])['Channel']
                assert 'RoleArn' not in changed, changed
                refused('BadRequestException', lambda: live.start_channel(ChannelId=bad), 400)
                live.update_channel(ChannelId=bad, RoleArn=role)
                try:
                    live.start_channel(ChannelId=bad)
                    raise AssertionError(name)
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'BadRequestException' and part in error.response['Error']['Message'], error.response['Error']
                assert live.describe_channel(ChannelId=bad)['State'] == 'IDLE'
                live.delete_channel(ChannelId=bad)

            # A participant needs the permission, and another team sees nothing.
            arn = live.describe_channel(ChannelId=first)['Arn']
            team.control('PUT', '/_simulator/v1/iam/principals/watcher/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['medialive:DescribeChannel', 'medialive:ListAlerts'], 'Resource': '*'}]})
            token = team.control('POST', '/_simulator/v1/access', {'Principal': 'watcher'})['AccessToken']
            watcher = team.client('medialive', token=token)
            assert watcher.describe_channel(ChannelId=first)['Arn'] == arn and watcher.list_alerts(ChannelId=first)['Alerts']
            for call in (lambda: watcher.start_channel(ChannelId=first), lambda: watcher.stop_channel(ChannelId=first)):
                refused('ForbiddenException', call, 403)
            for call in ('start_channel', 'stop_channel', 'list_alerts'):
                refused('NotFoundException', lambda: getattr(other.client('medialive'), call)(ChannelId=first), 404)

            for identifier in (first, second, third, fourth):
                live.delete_channel(ChannelId=identifier)
            with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as database:
                for table in ('aws_medialive_alerts', 'aws_medialive_schedule', 'aws_medialive_starts'):
                    assert database.execute(f'SELECT count(*) FROM {table}').fetchone() == (0,), table
            print('MediaLive passed Dolby audio through from Amazon S3 to HLS in Amazon S3, with schedule, alerts, recovery and refusals.')
        finally:
            for t in (team, other):
                if t.process is not None and t.process.poll() is None:
                    t.stop()


if __name__ == '__main__':
    main()
