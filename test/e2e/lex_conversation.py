"""Drive an Amazon Lex V2 bot through boto3 against the built binary.

fixture_values() builds the bot the lexv2-runtime catalog fixture talks to,
with the lexv2-models client. Run by hand (no CI step runs main()), this
script also checks two teams with separate processes, databases and tokens,
a participant whose identity policy is evaluated before anything is read, a
restart in the middle of a dialog, retries that end in AMAZON.FallbackIntent
and cleanup. It needs dist/tenkacloud-simulator and the pinned boto3.
"""
import tempfile

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/lex-conversation'


def prompt(text):
    return {'messageGroups': [{'message': {'plainTextMessage': {'value': text}}}], 'maxRetries': 1}


def build_bot(models, name='Florist'):
    bot = models.create_bot(botName=name, roleArn=ROLE, dataPrivacy={'childDirected': False}, idleSessionTTLInSeconds=300)['botId']
    locale = {'botId': bot, 'botVersion': 'DRAFT', 'localeId': 'en_US'}
    models.create_bot_locale(nluIntentConfidenceThreshold=0.4, **locale)
    flowers = models.create_slot_type(slotTypeName='FlowerTypes', valueSelectionSetting={'resolutionStrategy': 'TopResolution'},
                                      slotTypeValues=[{'sampleValue': {'value': 'roses'}, 'synonyms': [{'value': 'red roses'}]},
                                                      {'sampleValue': {'value': 'tulips'}}], **locale)['slotTypeId']
    utterances = [{'utterance': 'I want flowers'}, {'utterance': 'I want {Count} {FlowerType}'}]
    intent = models.create_intent(intentName='OrderFlowers', sampleUtterances=utterances, **locale)['intentId']
    flower = models.create_slot(intentId=intent, slotName='FlowerType', slotTypeId=flowers,
                                valueElicitationSetting={'slotConstraint': 'Required', 'promptSpecification': prompt('Which flowers?')}, **locale)['slotId']
    count = models.create_slot(intentId=intent, slotName='Count', slotTypeId='AMAZON.Number',
                               valueElicitationSetting={'slotConstraint': 'Required', 'promptSpecification': prompt('How many?')}, **locale)['slotId']
    models.update_intent(intentId=intent, intentName='OrderFlowers', sampleUtterances=utterances,
                         slotPriorities=[{'priority': 1, 'slotId': flower}, {'priority': 2, 'slotId': count}], **locale)
    assert models.build_bot_locale(**locale)['botLocaleStatus'] == 'Building'
    # The official waiter polls DescribeBotLocale until the locale is built.
    models.get_waiter('bot_locale_built').wait(WaiterConfig={'Delay': 1, 'MaxAttempts': 20}, **locale)
    assert models.create_bot_version(botId=bot, botVersionLocaleSpecification={'en_US': {'sourceBotVersion': 'DRAFT'}})['botVersion'] == '1'
    models.get_waiter('bot_version_available').wait(botId=bot, botVersion='1', WaiterConfig={'Delay': 1, 'MaxAttempts': 20})
    alias = models.create_bot_alias(botId=bot, botAliasName='live', botVersion='1', botAliasLocaleSettings={'en_US': {'enabled': True}})['botAliasId']
    return bot, alias


def fixture_values(team):
    bot, alias = build_bot(team.client('lexv2-models'), name='RuntimeFixture')
    return {'bot': bot, 'alias': alias}


def cleanup_bot(team, bot):
    models = team.client('lexv2-models')
    models.delete_bot(botId=bot, skipResourceInUseCheck=True)
    assert all(b['botId'] != bot for b in models.list_bots()['botSummaries'])


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-lex-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-lex-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            bot, alias = build_bot(a.client('lexv2-models'))
            where = {'botId': bot, 'botAliasId': alias, 'localeId': 'en_US'}
            runtime = a.client('lexv2-runtime')
            turn = runtime.recognize_text(sessionId='buyer-1', text='I want flowers', **where)
            assert turn['sessionState']['dialogAction'] == {'type': 'ElicitSlot', 'slotToElicit': 'FlowerType'}, turn['sessionState']
            assert turn['messages'][0]['content'] == 'Which flowers?'

            # Team B has its own process, database and token authority.
            refused('ResourceNotFoundException', lambda: b.client('lexv2-runtime').recognize_text(sessionId='buyer-1', text='hi', **where), 404)
            assert b.client('lexv2-models').list_bots()['botSummaries'] == []

            # A participant identity policy is evaluated before anything is read, also for a missing alias.
            a.control('PUT', '/_simulator/v1/iam/principals/lex-reader/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['lex:GetSession', 'lex:Describe*', 'lex:List*'], 'Resource': '*'}]})
            reader = a.client('lexv2-runtime', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'lex-reader'})['AccessToken'])
            assert reader.get_session(sessionId='buyer-1', **where)['sessionState']['intent']['state'] == 'InProgress'
            for denied in (lambda: reader.recognize_text(sessionId='buyer-1', text='roses', **where),
                           lambda: reader.recognize_text(sessionId='x1', text='roses', botId=bot, botAliasId='MISSING123', localeId='en_US'),
                           lambda: reader.delete_session(sessionId='buyer-1', **where)):
                refused('AccessDeniedException', denied, 403)

            # A restart in the middle of the dialog keeps the session.
            a.stop()
            a.start()
            runtime = a.client('lexv2-runtime')
            turn = runtime.recognize_text(sessionId='buyer-1', text='red roses', **where)
            assert turn['sessionState']['dialogAction']['slotToElicit'] == 'Count'
            done = runtime.recognize_text(sessionId='buyer-1', text='12', **where)
            state = done['sessionState']
            assert state['dialogAction']['type'] == 'Close' and state['intent']['state'] == 'ReadyForFulfillment', state
            assert state['intent']['slots']['FlowerType']['value']['interpretedValue'] == 'roses'
            assert state['intent']['slots']['Count']['value']['interpretedValue'] == '12'

            # A value that never resolves ends in AMAZON.FallbackIntent once maxRetries is used up.
            runtime.recognize_text(sessionId='buyer-2', text='I want flowers', **where)
            assert runtime.recognize_text(sessionId='buyer-2', text='daisies', **where)['sessionState']['dialogAction']['type'] == 'ElicitSlot'
            fallback = runtime.recognize_text(sessionId='buyer-2', text='orchids', **where)['sessionState']
            assert fallback['intent']['name'] == 'FallbackIntent' and fallback['dialogAction']['type'] == 'Close', fallback
            refused('UnknownOperationException', lambda: runtime.put_session(sessionId='buyer-3', sessionState={'dialogAction': {'type': 'ElicitIntent'}}, **where), 501)

            # Cleanup through the native operations.
            assert runtime.delete_session(sessionId='buyer-1', **where)['sessionId'] == 'buyer-1'
            refused('ResourceNotFoundException', lambda: runtime.get_session(sessionId='buyer-1', **where), 404)
            cleanup_bot(a, bot)
            refused('ResourceNotFoundException', lambda: runtime.get_session(sessionId='buyer-2', **where), 404)
            print('Amazon Lex V2 conversation passed')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main()
