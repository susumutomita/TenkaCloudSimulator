"""Real Cognito Console/Scalar participant operations and same-store administrative readback.

Pass --sdk on a neutral host for the pinned boto3 management and independent
participant clients. The local diagnostic uses the official SigV4 signer with
explicit simulator credentials and direct HTTP. Output contains counts only.
"""
import argparse
from contextlib import ExitStack, closing
from http.client import HTTPConnection
from importlib.metadata import version
import json
import os
from pathlib import Path
import re
import secrets
import socket
import sys
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from reflow import assert_reflow
from sts_session_lifecycle import LocalSimulator

PREFIX = 'AWSCognitoIdentityProviderService.'
MEDIA = 'application/x-amz-json-1.1'
FLOWS = ['ALLOW_USER_PASSWORD_AUTH', 'ALLOW_REFRESH_TOKEN_AUTH']
SPEC = '/_simulator/docs/cognito-password.json'
CONSOLE = '/_simulator/console/#/cognito-idp'
REGION = 'us-east-1'


def http(team, method, path, data, headers):
    with closing(HTTPConnection('127.0.0.1', team.port, timeout=8)) as connection:
        connection.request(method, path, data, headers)
        response = connection.getresponse()
        raw = response.read()
        return response.status, json.loads(raw) if raw else {}


def control(team, method, path, fields):
    status, data = http(team, method, path, json.dumps(fields), {'Content-Type':'application/json', 'X-Simulator-Token':team.token})
    assert 200 <= status < 300
    return data


def participant(team):
    name = 'cognito-learner'
    control(team,'PUT','/_simulator/v1/iam/principals/' + name + '/policy', {
        'Version':'2012-10-17','Statement':[{'Effect':'Allow','Action':'s3:ListAllMyBuckets','Resource':'*'}]})
    return control(team,'POST','/_simulator/v1/access',{'Principal':name})['AccessToken']


def operation_client(stack, team, sdk):
    if sdk:
        import boto3
        from botocore.exceptions import ClientError
        from cognito_groups import client
        from cognito_password import public_client
        session = boto3.Session()
        administrative = client(stack,session,team,'cognito-idp')
        application = public_client(stack,session,team)
        def call(op, fields, public=False):
            connection = application if public else administrative
            method, = [name for name, target in connection.meta.method_to_api_mapping.items() if target == op]
            try:
                result = getattr(connection,method)(**fields)
            except ClientError as error:
                return error.response['ResponseMetadata']['HTTPStatusCode'], {'__type':error.response['Error']['Code']}
            status = result.pop('ResponseMetadata')['HTTPStatusCode']
            return status, result
    else:
        from botocore.auth import SigV4Auth
        from botocore.awsrequest import AWSRequest
        from botocore.credentials import Credentials
        def call(op, fields, public=False):
            body = json.dumps(fields).encode()
            headers = {'Content-Type':MEDIA,'X-Amz-Target':PREFIX + op}
            if public:
                headers['X-Simulator-Token'] = team.token
            else:
                request = AWSRequest(method='POST', url=team.endpoint + '/', data=body, headers=headers)
                SigV4Auth(Credentials('TCSIMOPERATOR',team.token), 'cognito-idp', REGION).add_auth(request)
                headers = dict(request.headers)
            return http(team,'POST','/',body,headers)
    return call


def seed(call):
    status, value = call('CreateUserPool',{'PoolName':'participant-practice'})
    assert status == 200
    pool = value['UserPool']['Id']
    status, created = call('CreateUserPoolClient',{'UserPoolId':pool,'ClientName':'public-practice',
        'GenerateSecret':False,'ExplicitAuthFlows':FLOWS,'EnableTokenRevocation':True,'PreventUserExistenceErrors':'ENABLED'})
    assert status == 200
    return pool, created['UserPoolClient']['ClientId']


def audit(page, axe):
    assert_reflow(page)
    page.evaluate(axe.read_text())
    issues = page.evaluate("""async () => (await axe.run(document,{runOnly:{type:'tag',
        values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(e=>e.id)""")
    assert not issues, ('accessibility', issues)


def observe_storage(context, words, locale):
    # Record only whether a persistent write contains a secret. Retain transient
    # write values in this test's memory until all real issued tokens are known.
    writes = []
    def record(_source, value):
        writes.append(value)
    context.expose_binding('inspectStoredValue',record)
    context.add_init_script("""
      (() => {
        const visit = value => { try { window.inspectStoredValue(JSON.stringify(value)); } catch {} };
        const set = Storage.prototype.setItem;
        Storage.prototype.setItem = function(k,v) { visit([k,v]); return set.call(this,k,v) };
        for (const name of ['add','put']) {
          const fn = IDBObjectStore.prototype[name];
          IDBObjectStore.prototype[name] = function(...args) { visit(args); return fn.apply(this,args) };
        }
        localStorage.setItem('tenkacloud-simulator-locale', LOCALE);
      })();
    """.replace('LOCALE',json.dumps(locale)))
    def check(page):
        saved = page.evaluate("""async () => [location.href,JSON.stringify(localStorage),JSON.stringify(sessionStorage),
          ...await Promise.all((await indexedDB.databases()).map(async db => {
            const store=await new Promise((yes,no)=>{const q=indexedDB.open(db.name);q.onsuccess=()=>yes(q.result);q.onerror=no;});
            try {return JSON.stringify(await Promise.all([...store.objectStoreNames].map(name=>new Promise((yes,no)=>{
              const q=store.transaction(name).objectStore(name).getAll();q.onsuccess=()=>yes(q.result);q.onerror=no;}))));}
            finally{store.close();}
          }))]""")
        assert all(not any(token in (item or '') for token in words) for item in [*saved, *writes]), 'credential persisted in browser'
        assert all(token not in page.locator('body').inner_text() for token in words), 'credential rendered'
    return check


def browser_context(browser, team, token, width, locale, stores, stack, words):
    ctx = browser.new_context(viewport={'width':width,'height':900}, service_workers='block', reduced_motion='reduce')
    stack.callback(ctx.close)
    def bound(route):
        parsed = urlsplit(route.request.url)
        assert (parsed.scheme,parsed.netloc) == ('http',f'127.0.0.1:{team.port}')
        route.continue_()
    ctx.route('**/*',bound)
    login = ctx.request.post(team.endpoint+'/_simulator/login',form={'token':token},max_redirects=0)
    assert login.status == 303
    login.dispose()
    check = observe_storage(ctx,words,locale)
    page = ctx.new_page()
    stores.append((page,check))
    return page


def record_native(response, op, status):
    assert response.status == status, (op, response.status)
    headers = response.request.all_headers()
    assert headers['content-type'].split(';')[0] == MEDIA and headers['x-amz-target'] == PREFIX + op and headers.get('cookie')
    assert not {'authorization','x-simulator-token','x-simulator-principal'} & headers.keys()
    raw = response.body()
    if op == 'RevokeToken' and status==200:
        assert raw == b''
        return response.request.post_data_json, {}
    return response.request.post_data_json, json.loads(raw)


def scalar_send(page, team, op, example, fields, status):
    target = PREFIX + op
    page.get_by_role('button',name='Test Request (post /)',exact=True).click()
    dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button',name='Close Client',exact=True))
    request = dialog.get_by_role('region',name='Request: Send an application user request')
    request.get_by_role('tab',name='Headers',exact=True).press('Enter')
    row = request.get_by_role('row',name=re.compile('^Include X-Amz-Target in request'))
    row.get_by_role('button',name=re.compile(r'^AWSCognitoIdentityProviderService\.')).click()
    page.get_by_role('menuitem',name=target,exact=True).click()
    request.get_by_role('tab',name='Body',exact=True).press('Enter')
    editor = request.locator('.cm-content[contenteditable=true]:visible')
    editor.click()
    editor.press('ControlOrMeta+a')
    page.keyboard.insert_text(json.dumps(example))
    if status is None:
        native_requests = []
        def observe(req):
            if req.method=='POST' and req.url==team.endpoint+'/': native_requests.append(req)
        page.on('request',observe)
        dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
        expect(page.locator('#session-status')).to_contain_text('The simulator session changed.')
        assert len(native_requests)==0, 'native credential request after changed simulator scope'
        assert page.locator('#selection').evaluate('fieldset => fieldset.disabled')
        expect(page.get_by_label('App client ID',exact=True)).to_be_disabled()
        page.remove_listener('request',observe)
        dialog.get_by_role('button',name='Close Client',exact=True).click()
        return None
    with page.expect_response(lambda res:res.url == team.endpoint + '/' and res.request.method == 'POST') as sent:
        dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
    submitted, body = record_native(sent.value,op,status)
    assert submitted == fields, 'native request differs from selected example'
    output = dialog.locator('.response-section-content-body')
    if op == 'RevokeToken' and status == 200:
        expect(page.locator('#session-status')).to_contain_text('Cognito acknowledged revocation.')
        dialog.get_by_role('button',name='Close Client',exact=True).click()
        return body
    output = output.filter(has=page.get_by_role('link',name='Download Response Body',exact=True))
    try:
        expect(output).to_contain_text(next(iter(body),'{}'))
    except AssertionError:
        visible = dialog.inner_text()
        print(json.dumps({'render':op,'status':status,'panels':output.count(),
            'signUpReturned': 'UserConfirmed' in visible, 'binary':'Binary file' in visible,
            'responseError':'Failed to fetch' in visible, 'invalidURL':'Invalid URL' in visible,
            'feedback':page.locator('#session-status').inner_text()}),file=sys.stderr)
        raise
    if 'AuthenticationResult' in body:
        expect(output).to_contain_text('Bearer')
        assert all(key not in output.inner_text() for key in ('AccessToken','RefreshToken','IdToken'))
    dialog.get_by_role('button',name='Close Client',exact=True).click()
    return body


def click_observed(page, team, button, op, status, validates=None):
    with page.expect_response(lambda res:res.url == team.endpoint+'/' and res.request.headers.get('x-amz-target') == PREFIX+op) as sent:
        page.get_by_role('button',name=button,exact=True).click()
    incoming, result = record_native(sent.value,op,status)
    if validates:
        assert validates(incoming)
    return result


def exercise(binary, sdk, axe):
    username = 'learner'
    password = 'Aa7!' + secrets.token_hex(16)
    words = [password]
    receipts = {'signedManagementSDK':sdk,'participantSDKReadback':sdk,'scalar':[], 'console':[], 'audits':[]}
    with tempfile.TemporaryDirectory(prefix='cognito-panel-') as directory, ExitStack() as stack:
        teams = [LocalSimulator(Path(directory)/name,binary) for name in ('owner','peer')]
        for team in teams:
            team.start()
            stack.callback(team.close)
        owner, peer = teams
        owner_call, peer_call = [operation_client(stack,team,sdk) for team in teams]
        pool, cid = seed(owner_call)
        ppool, pcid = seed(peer_call)
        assert ppool != pool and pcid != cid
        signed_in_token = participant(owner)
        tools = stack.enter_context(sync_playwright())
        browser = stack.enter_context(tools.chromium.launch(chromium_sandbox=True,executable_path=os.environ['CHROMIUM_EXECUTABLE']))
        stores = []
        ref = browser_context(browser,owner,signed_in_token,1365,'en',stores,stack,words)
        with ref.expect_response(lambda res:res.url == owner.endpoint + SPEC) as loaded:
            ref.goto(owner.endpoint+'/_simulator/docs/cognito-password.html')
        examples = loaded.value.json()['paths']['/']['post']['requestBody']['content'][MEDIA]['examples']
        ref.get_by_label('App client ID',exact=True).fill(cid)
        ref.get_by_label('Username',exact=True).fill(username)
        def send(op,label,data,status):
            result = scalar_send(ref,owner,op,examples[label]['value'],data,status)
            receipts['scalar'].append([op,status])
            return result
        def supply():
            ref.get_by_label('Password',exact=True).fill(password)
        supply()
        sub = send('SignUp','SignUp',{'ClientId':cid,'Username':username,'Password':password},200)['UserSub']
        login = {'ClientId':cid,'AuthFlow':'USER_PASSWORD_AUTH','AuthParameters':{'USERNAME':username,'PASSWORD':password}}
        supply()
        assert send('InitiateAuth','Password sign-in',login,400)['__type']=='UserNotConfirmedException'
        assert owner_call('AdminConfirmSignUp',{'UserPoolId':pool,'Username':username})[0] == 200
        status, user = owner_call('AdminGetUser',{'UserPoolId':pool,'Username':username})
        assert status == 200 and user['UserStatus']=='CONFIRMED' and {'Name':'sub','Value':sub} in user['UserAttributes']
        supply()
        original = send('InitiateAuth','Password sign-in',login,200)['AuthenticationResult']
        words.extend(original[k] for k in ('AccessToken','IdToken','RefreshToken'))
        selected = {'AccessToken':original['AccessToken']}
        assert send('GetUser','GetUser',selected,200)['Username']==username
        renewed = send('InitiateAuth','Refresh session',{'ClientId':cid,'AuthFlow':'REFRESH_TOKEN_AUTH',
            'AuthParameters':{'REFRESH_TOKEN':original['RefreshToken']}},200)['AuthenticationResult']
        assert 'RefreshToken' not in renewed and renewed['AccessToken'] != original['AccessToken']
        words.extend(renewed[k] for k in ('AccessToken','IdToken'))
        current = {'AccessToken':renewed['AccessToken']}
        assert send('GetUser','GetUser',current,200)['UserAttributes']==[{'Name':'sub','Value':sub}]
        for page,check in stores: check(page)

        panel = browser_context(browser,owner,signed_in_token,390,'ja',stores,stack,words)
        panel.goto(owner.endpoint+'/_simulator/console/#/home')
        panel.get_by_role('link',name='Amazon Cognito',exact=True).click()
        panel.get_by_label('アプリクライアント ID',exact=True).fill(cid)
        panel.get_by_label('ユーザー名',exact=True).fill(username)
        panel.get_by_label('パスワード',exact=True).fill(password)
        with panel.expect_response(lambda res:res.url == owner.endpoint+'/' and res.request.headers.get('x-amz-target')==PREFIX+'GetUser') as confirmed:
            family = click_observed(panel,owner,'アプリにサインイン','InitiateAuth',200,lambda data:data==login)['AuthenticationResult']
        assert record_native(confirmed.value,'GetUser',200)[1]['UserAttributes']==[{'Name':'sub','Value':sub}]
        expect(panel.get_by_text(sub,exact=True)).to_be_visible()
        words.extend(family[k] for k in ('AccessToken','IdToken','RefreshToken'))
        assert family['RefreshToken']!=original['RefreshToken']
        panel.get_by_role('button',name='現在の利用者を確認').focus()
        assert panel.evaluate('document.activeElement.tagName')=='BUTTON'
        audit(panel,axe)
        receipts['audits'].append(['ja','verified',390])
        receipts['console'].extend([['InitiateAuth',200],['GetUser',200]])

        assert send('RevokeToken','RevokeToken',{'ClientId':cid,'Token':original['RefreshToken']},200)=={}
        assert send('GetUser','GetUser',current,400)['__type']=='NotAuthorizedException'
        expect(ref.locator('#session-status')).to_have_text('Cognito could not verify the selected user.')
        for access in (original['AccessToken'],renewed['AccessToken']):
            code, rejected = owner_call('GetUser',{'AccessToken':access},True)
            assert code==400 and rejected['__type']=='NotAuthorizedException'
        assert owner_call('InitiateAuth',{'ClientId':cid,'AuthFlow':'REFRESH_TOKEN_AUTH','AuthParameters':{'REFRESH_TOKEN':original['RefreshToken']}},True)[0]==400
        assert peer_call('GetUser',{'AccessToken':family['AccessToken']},True)[0]==400
        assert owner_call('RevokeToken',{'Token':family['RefreshToken'],'ClientId':pcid},True)[0]==400
        assert owner_call('GetUser',{'AccessToken':family['AccessToken']},True)[0]==200
        for page,check in stores: check(page)

        # Closing the reference discards its in-memory binding. Scalar keeps no
        # credential in its request history even after both sign-in and renewal.
        ref.reload()
        expect(ref.get_by_role('status')).to_contain_text('No application session selected.')
        assert ref.get_by_label('App client ID',exact=True).input_value()==''
        ref.get_by_label('App client ID',exact=True).fill(cid)
        ref.get_by_label('Username',exact=True).fill(username)
        supply()
        # The same-origin cookie changes while this mounted reference is open.
        changed = ref.context.request.post(owner.endpoint+'/_simulator/login',form={'token':owner.token},max_redirects=0)
        assert changed.status==303
        changed.dispose()
        scalar_send(ref,owner,'InitiateAuth',examples['Password sign-in']['value'],None,None)
        english = browser_context(browser,owner,signed_in_token,1365,'en',stores,stack,words)
        english.goto(owner.endpoint+CONSOLE)
        expect(english.get_by_role('heading',name='Cognito user pools')).to_be_visible()
        audit(english,axe)
        receipts['audits'].append(['en','enrollment',1365])

        for team in teams:
            team.close()
            team.start()
        assert owner_call('GetUser',{'AccessToken':family['AccessToken']},True)[0]==200
        assert owner_call('GetUser',current,True)[0]==400
        assert peer_call('GetUser',{'AccessToken':family['AccessToken']},True)[0]==400
        # Reauthenticate the same participant after restarting the token authority.
        signed_in_token = participant(owner)
        for page in (panel,english):
            result = page.context.request.post(owner.endpoint+'/_simulator/login',form={'token':signed_in_token},max_redirects=0)
            assert result.status==303
            result.dispose()
        target = lambda res: res.url==owner.endpoint+'/' and res.request.headers.get('x-amz-target')==PREFIX+'GetUser'
        with panel.expect_response(target) as read:
            browser_fresh = click_observed(panel,owner,'セッションを更新','InitiateAuth',200,
                lambda data:data == {'ClientId':cid,'AuthFlow':'REFRESH_TOKEN_AUTH','AuthParameters':{'REFRESH_TOKEN':family['RefreshToken']}})['AuthenticationResult']
        assert record_native(read.value,'GetUser',200)[1]['UserAttributes']==[{'Name':'sub','Value':sub}]
        assert 'RefreshToken' not in browser_fresh
        words.extend(browser_fresh[k] for k in ('AccessToken','IdToken'))
        with panel.expect_response(target) as refused:
            click_observed(panel,owner,'セッションを失効','RevokeToken',200,
                lambda data:data == {'ClientId':cid,'Token':family['RefreshToken']})
        assert record_native(refused.value,'GetUser',400)[1]['__type']=='NotAuthorizedException'
        expect(panel.get_by_text('セッションを失効しました。',exact=False)).to_be_visible()
        for token in (family['AccessToken'],browser_fresh['AccessToken']):
            rejected_status, rejection = owner_call('GetUser',{'AccessToken':token},True)
            assert rejected_status==400 and rejection['__type']=='NotAuthorizedException'
        receipts['console'].extend([['InitiateAuth',200],['GetUser',200],['RevokeToken',200],['GetUser',400]])

        # Lose the acknowledgment only after the real app accepted sign-up.
        # The mounted form must not issue a second command or infer confirmation.
        english.get_by_label('App client ID',exact=True).fill(cid)
        english.get_by_label('Username',exact=True).fill('uncertain-user')
        english.get_by_label('Password',exact=True).fill(password)
        staged = []
        def lose_signup(route):
            if route.request.headers.get('x-amz-target') != PREFIX+'SignUp':
                route.continue_()
                return
            response = route.fetch()
            assert response.status==200 and response.json()['UserConfirmed'] is False
            staged.append(response.json()['UserSub'])
            response.dispose()
            route.abort('failed')
        english.route(owner.endpoint+'/',lose_signup)
        english.get_by_role('button',name='Sign up',exact=True).click()
        expect(english.get_by_text('The request outcome is unknown.',exact=False)).to_be_visible()
        expect(english.get_by_role('button',name='Sign up',exact=True)).to_be_disabled()
        assert len(staged)==1
        status, durable = owner_call('AdminGetUser',{'UserPoolId':pool,'Username':'uncertain-user'})
        assert status==200 and durable['UserStatus']=='UNCONFIRMED' and {'Name':'sub','Value':staged[0]} in durable['UserAttributes']
        english.unroute(owner.endpoint+'/',lose_signup)
        english.get_by_role('button',name='Discard local credentials',exact=True).click()
        expect(english.get_by_role('heading',name='Verified user',exact=True)).to_have_count(0)
        receipts['lostAcknowledgement'] = True

        # Hold a response from a real current-user read while its component
        # unmounts. A fresh panel cannot inherit its verified subject or family.
        english.get_by_label('Username',exact=True).fill(username)
        english.get_by_label('Password',exact=True).fill(password)
        with english.expect_response(target) as first_read:
            late_family = click_observed(english,owner,'Sign in to application','InitiateAuth',200)['AuthenticationResult']
        assert record_native(first_read.value,'GetUser',200)[1]['Username']==username
        words.extend(late_family[k] for k in ('AccessToken','IdToken','RefreshToken'))
        expect(english.get_by_text(sub,exact=True)).to_be_visible()
        held = []
        def hold_read(route):
            if route.request.headers.get('x-amz-target') != PREFIX+'GetUser':
                route.fallback()
                return
            response = route.fetch()
            assert response.status==200 and response.json()['UserAttributes']==[{'Name':'sub','Value':sub}]
            held.append((route,response))
        english.route(owner.endpoint+'/',hold_read)
        english.get_by_role('button',name='Check current user',exact=True).click()
        for _ in range(100):
            if held: break
            english.wait_for_timeout(25)
        assert len(held)==1
        english.goto(owner.endpoint+'/_simulator/console/#/home')
        expect(english.get_by_role('link',name='Amazon Cognito',exact=True)).to_be_visible()
        for route,response in held:
            try:
                route.fulfill(response=response)
            finally:
                response.dispose()
        english.unroute(owner.endpoint+'/',hold_read)
        english.get_by_role('link',name='Amazon Cognito',exact=True).click()
        expect(english.get_by_role('heading',name='Cognito user pools',exact=True)).to_be_visible()
        expect(english.get_by_role('button',name='Check current user',exact=True)).to_have_count(0)
        expect(english.get_by_text(sub,exact=True)).to_have_count(0)
        assert english.get_by_label('App client ID',exact=True).input_value()==''
        receipts['retiredRead'] = True

        # A lost issuance can have a real live family without giving the panel
        # a verified user or permission to automatically sign in again.
        english.get_by_label('App client ID',exact=True).fill(cid)
        english.get_by_label('Username',exact=True).fill(username)
        english.get_by_label('Password',exact=True).fill(password)
        issued = []
        def lose_issue(route):
            if route.request.headers.get('x-amz-target') != PREFIX+'InitiateAuth':
                route.fallback()
                return
            response=route.fetch()
            assert response.status==200
            retained=response.json()['AuthenticationResult']
            issued.append(retained['AccessToken'])
            words.extend(retained[k] for k in ('AccessToken','IdToken','RefreshToken'))
            response.dispose()
            route.abort('failed')
        english.route(owner.endpoint+'/',lose_issue)
        english.get_by_role('button',name='Sign in to application',exact=True).click()
        expect(english.get_by_text('The request outcome is unknown.',exact=False)).to_be_visible()
        expect(english.get_by_role('button',name='Sign in to application',exact=True)).to_be_disabled()
        expect(english.get_by_role('heading',name='Verified user',exact=True)).to_have_count(0)
        assert len(issued)==1
        status, live=owner_call('GetUser',{'AccessToken':issued[0]},True)
        assert status==200 and live['UserAttributes']==[{'Name':'sub','Value':sub}]
        english.unroute(owner.endpoint+'/',lose_issue)
        english.get_by_role('button',name='Discard local credentials',exact=True).click()
        english.get_by_label('Password',exact=True).fill(password)
        changed = english.context.request.post(owner.endpoint+'/_simulator/login',form={'token':owner.token},max_redirects=0)
        assert changed.status==303
        changed.dispose()
        requests = []
        english.on('request',lambda req: requests.append(req) if req.method=='POST' and req.url==owner.endpoint+'/' else None)
        english.get_by_role('button',name='Sign in to application',exact=True).click()
        expect(english.get_by_text('The simulator session changed.',exact=False)).to_be_visible()
        assert not requests
        receipts['changedPrincipalBeforeSend'] = ['console','scalar']
        receipts['unacknowledgedValidIssuance'] = True
        for page,check in stores: check(page)
        assert owner_call('DeleteUserPoolClient',{'UserPoolId':pool,'ClientId':cid})[0]==200
        assert peer_call('DeleteUserPoolClient',{'UserPoolId':ppool,'ClientId':pcid})[0]==200
        assert owner_call('DeleteUserPool',{'UserPoolId':pool})[0]==200
        assert peer_call('DeleteUserPool',{'UserPoolId':ppool})[0]==200
    assert not Path(directory).exists()
    return {**receipts,'twoTeams':True,'reopened':True,'credentialStorageClean':True,'cleanup':True}


def main():
    parser=argparse.ArgumentParser()
    parser.add_argument('--sdk',action='store_true')
    args=parser.parse_args()
    if args.sdk:
        assert not any(key.startswith(('AWS_','BOTO_')) for key in os.environ), 'stock SDK requires a neutral host'
    assert version('boto3')=='1.42.0' and version('botocore')=='1.41.6'
    binary=Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
    axe=Path(os.environ['AXE_SCRIPT']).resolve(strict=True)
    assert [name for _,name in socket.if_nameindex()] == ['lo']
    assert all(int(line.split()[1],16)==0 for line in Path('/proc/self/status').read_text().splitlines()
               if line.startswith(('CapInh:', 'CapPrm:', 'CapEff:', 'CapBnd:', 'CapAmb:')))
    print(json.dumps(exercise(binary,args.sdk,axe)))


if __name__=='__main__':
    # Browser assertion messages can contain element text or submitted bodies.
    # Report only the failing source location and type.
    try:
        main()
    except Exception as exc:
        import traceback
        trace=[(Path(row.filename).name,row.lineno) for row in traceback.extract_tb(exc.__traceback__)]
        print(json.dumps({'failure':type(exc).__name__,'locations':trace}),file=sys.stderr)
        sys.exit(1)
