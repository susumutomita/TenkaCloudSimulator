"""Drive Amazon Polly lexicons and voices through boto3 against the built binary, with a restart.

Speech synthesis and synthesis tasks are refused with HTTP 501; this script
proves they stay refused and that nothing reaches S3.
"""
import tempfile

from aws_catalog import Team, call, refused
from aws_catalog_console import expect_record
from scalar_reference import Reference

ENTRY = '<lexeme><grapheme>W3C</grapheme><alias>World Wide Web Consortium</alias></lexeme>'


def lexicon(alphabet, language, body):
    return ('<?xml version="1.0" encoding="UTF-8"?><lexicon version="1.0" '
            'xmlns="http://www.w3.org/2005/01/pronunciation-lexicon" alphabet="%s" xml:lang="%s">%s</lexicon>' % (alphabet, language, body))


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            polly = team.client('polly')
            content = lexicon('ipa', 'en-US', ENTRY)
            call(polly, 'put_lexicon', Name='W3C', Content=content)
            got = call(polly, 'get_lexicon', Name='W3C')
            attributes = got['LexiconAttributes']
            assert got['Lexicon']['Content'] == content
            assert (attributes['Alphabet'], attributes['LanguageCode'], attributes['LexemesCount'], attributes['Size']) == ('ipa', 'en-US', 1, len(content)), attributes
            assert attributes['LexiconArn'] == 'arn:aws:polly:us-east-1:000000000000:lexicon/W3C'

            refused('UnsupportedPlsAlphabetException', lambda: call(polly, 'put_lexicon', Name='W3C', Content=lexicon('arpabet', 'en-US', ENTRY)), 400)
            refused('InvalidLexiconException', lambda: call(polly, 'put_lexicon', Name='bad', Content='not xml'), 400)
            assert call(polly, 'get_lexicon', Name='W3C')['Lexicon']['Content'] == content, 'a refused PutLexicon changed the lexicon'
            assert [x['Name'] for x in call(polly, 'list_lexicons')['Lexicons']] == ['W3C']

            for name, run in {
                'SynthesizeSpeech': lambda: call(polly, 'synthesize_speech', OutputFormat='mp3', Text='hi', VoiceId='Joanna'),
                'StartSpeechSynthesisTask': lambda: call(polly, 'start_speech_synthesis_task', OutputFormat='mp3', OutputS3BucketName='bucket', Text='hi', VoiceId='Joanna'),
                'GetSpeechSynthesisTask': lambda: call(polly, 'get_speech_synthesis_task', TaskId='task'),
                'ListSpeechSynthesisTasks': lambda: call(polly, 'list_speech_synthesis_tasks'),
            }.items():
                refused('UnknownOperationException', run, 501)

            voices = [v for page in polly.get_paginator('describe_voices').paginate() for v in page['Voices']]
            assert len(voices) == 100, len(voices)
            joanna = next(v for v in voices if v['Id'] == 'Joanna')
            assert joanna == {'Id': 'Joanna', 'Name': 'Joanna', 'Gender': 'Female', 'LanguageCode': 'en-US', 'LanguageName': 'US English',
                              'SupportedEngines': ['generative', 'neural', 'standard']}, joanna
            hindi = call(polly, 'describe_voices', LanguageCode='hi-IN', IncludeAdditionalLanguageCodes=True)['Voices']
            assert [(v['Id'], v['AdditionalLanguageCodes']) for v in hindi] == [('Aditi', ['hi-IN']), ('Kajal', ['hi-IN'])], hindi
            assert call(polly, 'describe_voices', LanguageCode='hi-IN', IncludeAdditionalLanguageCodes=False)['Voices'] == []
            refused('InvalidNextTokenException', lambda: call(polly, 'describe_voices', NextToken='x'), 400)

            s3 = team.client('s3')
            assert call(s3, 'list_buckets')['Buckets'] == [], 'a refused synthesis task created an S3 bucket'
            refused('NoSuchBucket', lambda: call(s3, 'list_objects_v2', Bucket='bucket'), 404)

            # The API reference and the console read the same lexicon and voices.
            with Reference(team) as reference:
                seen = reference.rest('polly', 'GetLexicon', 'GET', '/v1/lexicons/{LexiconName}', {'LexiconName': 'W3C'})
                assert seen['Lexicon']['Content'] == content and seen['LexiconAttributes']['LexemesCount'] == 1, seen
                assert reference.rest('polly', 'DescribeVoices', 'GET', '/v1/voices')['Voices'] == voices
                with reference.console('Amazon Polly') as page:
                    expect_record(page, {'Name': 'W3C', 'Alphabet': 'ipa', 'Language': 'en-US', 'Lexemes': '1', 'Size (characters)': str(len(content))})

            other = team.client('polly', region='ap-northeast-1')
            assert call(other, 'list_lexicons')['Lexicons'] == []
            assert call(other, 'describe_voices', Engine='long-form')['Voices'] == [], 'long-form voices exist only in us-east-1'
            refused('LexiconNotFoundException', lambda: call(other, 'get_lexicon', Name='W3C'), 404)

            team.stop()
            team.start()
            polly = team.client('polly')
            again = call(polly, 'get_lexicon', Name='W3C')
            assert again['Lexicon']['Content'] == content and again['LexiconAttributes']['LastModified'] == attributes['LastModified']

            call(polly, 'delete_lexicon', Name='W3C')
            refused('LexiconNotFoundException', lambda: call(polly, 'get_lexicon', Name='W3C'), 404)
            assert call(polly, 'list_lexicons')['Lexicons'] == []
        finally:
            if team.process:
                team.stop()
    print('polly lexicons: ok')


if __name__ == '__main__':
    main()
