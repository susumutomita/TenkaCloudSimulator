"""Native WAF Cloudscape round-trip; requires root-integrated WAF route/backend.

This verifies actual SDK state, optimistic concurrency, desktop/mobile reflow and
browser containment. Real API Gateway Count/Block→Lambda is a separate mandatory
integration gate; this helper alone does not complete the WAF service.
"""
import json,os,re,shutil,sys
from pathlib import Path
sys.path.insert(0,str(Path(__file__).resolve().parent))
from check import running,boto3,Config,sync_playwright,expect,REPORTS,assert_reflow

def client(endpoint,token,service='wafv2'):
 c=boto3.client(service,endpoint_url=endpoint,region_name='us-east-1',aws_access_key_id='TCSIMLOCAL',aws_secret_access_key='dummy',config=Config(retries={'max_attempts':0}))
 c.meta.events.register('before-sign',lambda request,**kwargs:request.headers.add_header('X-Simulator-Token',token))
 return c

def choose(page,label,value):
 page.get_by_label(label,exact=True).click()
 page.get_by_role('option',name=value,exact=True).click()

with running(authenticated=True) as (endpoint,token),sync_playwright() as p:
 waf=client(endpoint,token)
 browser=p.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium'),args=['--no-sandbox'])
 context=browser.new_context(viewport={'width':1440,'height':1000},bypass_csp=bool(os.environ.get('AXE_SCRIPT_PATH')));page=context.new_page();errors=[];outside=[]
 page.on('pageerror',lambda error:errors.append(str(error)))
 def route(r):
  if r.request.url.startswith(endpoint+'/'):r.continue_()
  else:outside.append(r.request.url);r.abort()
 page.route('**/*',route);page.goto(endpoint+'/_simulator/console/');page.get_by_label('Access token',exact=True).fill(token);page.get_by_role('button',name='Open sandbox',exact=True).click()
 page.get_by_role('button',name='Services',exact=True).click();page.get_by_role('menuitem',name='AWS WAF',exact=True).click()
 page.get_by_role('button',name='Create web ACL',exact=True).click()
 page.get_by_label('Name',exact=True).fill('dummy-console-waf')
 page.get_by_label('Description - optional',exact=True).fill('Local dummy data')
 # Locale changes the rendered form, not its draft, region or action choice.
 page.get_by_label('Language',exact=True).select_option('ja')
 expect(page.locator('html')).to_have_attribute('lang','ja')
 expect(page.get_by_role('heading',level=1,name='保護パック（ウェブ ACL）を作成',exact=True)).to_be_visible()
 expect(page.get_by_text('独立したローカル AWS WAF シミュレーター',exact=True)).to_be_visible()
 expect(page.get_by_label('名前',exact=True)).to_have_value('dummy-console-waf')
 expect(page.get_by_label('説明（任意）',exact=True)).to_have_value('Local dummy data')
 expect(page.get_by_label('リージョン',exact=True)).to_have_value('us-east-1')
 action=page.get_by_label('ウェブ ACL のデフォルトアクション',exact=True)
 expect(action).to_contain_text('許可')
 action.click()
 # Choose the unselected option. Cloudscape augments the accessible name of
 # the already selected option; reopening the same choice proves no transition.
 block_option=page.get_by_role('option',name='ブロック',exact=True)
 expect(block_option).to_be_visible()
 block_option.click()
 expect(action).to_contain_text('ブロック')
 expect(page.get_by_role('button',name='キャンセル',exact=True)).to_be_visible()
 expect(page.get_by_role('button',name='ウェブ ACL を作成',exact=True)).to_be_visible()
 page.get_by_label('言語',exact=True).select_option('en')
 expect(page.locator('html')).to_have_attribute('lang','en')
 expect(page.get_by_role('heading',level=1,name='Create protection pack (web ACL)',exact=True)).to_be_visible()
 expect(page.get_by_label('Name',exact=True)).to_have_value('dummy-console-waf')
 expect(page.get_by_label('Description - optional',exact=True)).to_have_value('Local dummy data')
 expect(page.get_by_label('Default web ACL action',exact=True)).to_contain_text('Block')
 assert_reflow(page);page.screenshot(path=str(REPORTS/'wafv2-create-desktop.png'),full_page=True)
 page.set_viewport_size({'width':390,'height':844});assert_reflow(page);page.screenshot(path=str(REPORTS/'wafv2-create-mobile.png'),full_page=True);page.set_viewport_size({'width':1440,'height':1000})
 page.get_by_role('button',name='Create web ACL',exact=True).click();expect(page.get_by_role('heading',name='dummy-console-waf',exact=True)).to_be_visible()
 summary=waf.list_web_acls(Scope='REGIONAL')['WebACLs'];assert len(summary)==1;identifier=summary[0]['Id']
 def get():return waf.get_web_acl(Name='dummy-console-waf',Id=identifier,Scope='REGIONAL')
 created=get()['WebACL']
 assert created['DefaultAction']=={'Block':{}} and created['Description']=='Local dummy data'
 # Exact original statement semantics. boto3 uses bytes while native wire JSON uses base64.
 statement={'AndStatement':{'Statements':[{'ByteMatchStatement':{'SearchString':'L3dwLWpzb24vYmF0Y2gvdjE=','FieldToMatch':{'UriPath':{}},'PositionalConstraint':'ENDS_WITH','TextTransformations':[{'Priority':0,'Type':'NONE'}]}},{'SqliMatchStatement':{'FieldToMatch':{'Body':{'OversizeHandling':'CONTINUE'}},'TextTransformations':[{'Priority':0,'Type':'URL_DECODE'}]}}]}}
 page.get_by_role('button',name='Add rule',exact=True).click();page.get_by_label('Rule name',exact=True).fill('batch-sqli');page.get_by_label('Statement JSON',exact=True).fill(json.dumps(statement))
 # A click returns before the async React handler commits the native write.
 # Observe this operation's acknowledgement, then its refreshed rule table.
 with page.expect_response(lambda response: response.url==endpoint+'/' and response.request.headers.get('x-amz-target')=='AWSWAF_20190729.UpdateWebACL') as update_response:
  page.get_by_role('button',name='Save',exact=True).click()
 assert update_response.value.status==200,update_response.value.text()
 assert update_response.value.json()['NextLockToken']
 expect(page.get_by_role('heading',name='dummy-console-waf',exact=True)).to_be_visible()
 expect(page.get_by_text('Rule saved.',exact=True)).to_be_visible()
 expect(page.get_by_role('radio',name='Select batch-sqli',exact=True)).to_be_visible()
 original=get()['WebACL'];rule=original['Rules'][0];assert rule['Action']=={'Count':{}} and rule['Statement']['AndStatement']['Statements'][0]['ByteMatchStatement']['SearchString']==b'/wp-json/batch/v1'
 page.get_by_role('radio',name='Select batch-sqli',exact=True).check();page.get_by_role('button',name='Edit rule',exact=True).click();choose(page,'Action','Block')
 # A second SDK session changes the same object while the browser holds its old token.
 current=get();acl=current['WebACL'];waf.update_web_acl(Name=acl['Name'],Id=acl['Id'],Scope='REGIONAL',LockToken=current['LockToken'],DefaultAction=acl['DefaultAction'],Rules=acl['Rules'],VisibilityConfig=acl['VisibilityConfig'],Description='Changed in another session')
 page.get_by_role('button',name='Save',exact=True).click();expect(page.get_by_text('Web ACL changed in another session',exact=True)).to_be_visible();assert get()['WebACL']['Rules'][0]['Action']=={'Count':{}}
 page.get_by_role('button',name='Reload latest web ACL',exact=True).click();page.get_by_role('radio',name='Select batch-sqli',exact=True).check();page.get_by_role('button',name='Edit rule',exact=True).click();choose(page,'Action','Block')
 # Keyboard activates the actual save button; no evaluate() state mutation.
 page.get_by_role('button',name='Save',exact=True).focus()
 # The previous success notice can still be visible in the edit form. It is
 # insufficient evidence for this distinct write, including keyboard activation.
 with page.expect_response(lambda response: response.url==endpoint+'/' and response.request.headers.get('x-amz-target')=='AWSWAF_20190729.UpdateWebACL') as update_response:
  page.keyboard.press('Enter')
 assert update_response.value.status==200,update_response.value.text()
 assert update_response.value.json()['NextLockToken']
 expect(page.get_by_role('heading',name='dummy-console-waf',exact=True)).to_be_visible()
 expect(page.get_by_text('Rule saved.',exact=True)).to_be_visible()
 saved=get()['WebACL'];assert saved['Rules'][0]['Action']=={'Block':{}};assert saved['Rules'][0]['Statement']==rule['Statement'];assert saved['VisibilityConfig']==original['VisibilityConfig'];assert saved['Description']=='Changed in another session'
 assert_reflow(page);page.screenshot(path=str(REPORTS/'wafv2-rules-desktop.png'),full_page=True);page.set_viewport_size({'width':390,'height':844});assert_reflow(page);page.screenshot(path=str(REPORTS/'wafv2-rules-mobile.png'),full_page=True);page.set_viewport_size({'width':1440,'height':1000})
 # A rate-based rule for an Application Load Balancer, both set in the console.
 ec2,elb=client(endpoint,token,'ec2'),client(endpoint,token,'elbv2')
 vpc=ec2.create_vpc(CidrBlock='10.93.0.0/16')['Vpc']['VpcId']
 subnets=[ec2.create_subnet(VpcId=vpc,CidrBlock=f'10.93.{index}.0/24',AvailabilityZone='us-east-1'+zone)['Subnet']['SubnetId'] for index,zone in ((1,'a'),(2,'b'))]
 group=ec2.create_security_group(GroupName='console-web',Description='local group',VpcId=vpc)['GroupId']
 balancer=elb.create_load_balancer(Name='console-web',Subnets=subnets,SecurityGroups=[group])['LoadBalancers'][0]['LoadBalancerArn']
 page.get_by_role('button',name='Add rule',exact=True).click();page.get_by_label('Rule name',exact=True).fill('rate')
 page.get_by_label('Statement JSON',exact=True).fill(json.dumps({'RateBasedStatement':{'Limit':100,'AggregateKeyType':'IP'}}));choose(page,'Action','Block')
 page.get_by_role('button',name='Save',exact=True).click()
 expect(page.get_by_role('radio',name='Select rate',exact=True)).to_be_visible()
 assert get()['WebACL']['Rules'][1]['Statement']=={'RateBasedStatement':{'Limit':100,'EvaluationWindowSec':300,'AggregateKeyType':'IP'}}
 page.get_by_role('tab',name='Associated AWS resources',exact=True).click()
 page.get_by_role('button',name='Add AWS resources',exact=True).click();page.get_by_label('Resource ARN',exact=True).fill(balancer)
 page.get_by_role('button',name='Add AWS resources',exact=True).click()
 expect(page.get_by_text('AWS resource associated.',exact=True)).to_be_visible();expect(page.get_by_text(balancer,exact=True)).to_be_visible()
 assert waf.get_web_acl_for_resource(ResourceArn=balancer)['WebACL']['Id']==identifier
 assert_reflow(page);page.screenshot(path=str(REPORTS/'wafv2-resources-desktop.png'),full_page=True)
 page.get_by_role('button',name='Remove association',exact=True).click();page.get_by_role('button',name='Remove association',exact=True).click()
 expect(page.get_by_text('AWS resource disassociated.',exact=True)).to_be_visible()
 assert 'WebACL' not in waf.get_web_acl_for_resource(ResourceArn=balancer)
 axe=os.environ.get('AXE_SCRIPT_PATH')
 if axe:
  page.add_script_tag(path=axe)
  for width in (1440,390):
   page.set_viewport_size({'width':width,'height':1000});assert_reflow(page);page.screenshot(path=str(REPORTS/('wafv2-audit-'+str(width)+'.png')),full_page=True,animations='disabled');audit=page.evaluate("async()=>await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})");assert not audit['violations'],audit['violations']
 page.get_by_role('button',name='Delete web ACL',exact=True).click();page.get_by_label('Enter web ACL name to confirm',exact=True).fill('dummy-console-waf');page.get_by_role('button',name='Delete web ACL',exact=True).click();expect(page.get_by_text('Web ACL deleted.',exact=True)).to_be_visible();assert waf.list_web_acls(Scope='REGIONAL')['WebACLs']==[]
 assert errors==[],errors;assert outside==[],outside;browser.close()
 print(json.dumps({'nativeCloudscapeWAFRoundTrip':True,'countToBlockPreservesStatementAndVisibility':True,'staleLockRejectedAndReloaded':True,'keyboardSave':True,'loadBalancerRateRule':True,'desktopMobileReflow':True,'axe':bool(axe),'externalRequests':0,'browserErrors':0,'teardown':'DELETED','authenticatedAWSScreenObserved':False,'actualHTTPCountBlockVerifiedHere':False}))
