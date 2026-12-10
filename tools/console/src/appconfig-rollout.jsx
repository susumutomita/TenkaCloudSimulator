import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {createVersionRequest,deploymentRequest,deploymentRows,deploymentsRequest,eventLogRows,hostedVersionRows,hostedVersionsRequest,
  startDeploymentRequest,stopDeploymentRequest,validateRequest,validationRows} from './appconfig-rollout.mjs';

const json=(value)=>{try{return value?JSON.parse(value):{}}catch{return {}}};
async function call(request,region,signal,{path,method,headers,body}) {
  const response=await request(path,{method,signal,headers:{'X-Simulator-Service':'appconfig','X-Simulator-Region':region,...headers},...(body!==undefined&&{body})});
  const text=response.status===204?'':await response.text();
  return {ok:response.ok,status:response.status,body:json(text)};
}
const fail=result=>Error(result.body.Message||result.body.message||'HTTP '+result.status);
const options=(rows,label)=>rows.map(r=>({value:r.Id,label:label(r),description:r.Id}));
const Pick=({label,value,values,change,disabled})=><FormField label={label}><Select ariaLabel={label} disabled={disabled} selectedOption={values.find(o=>o.value===value)||null}
  options={values} onChange={e=>change(e.detail.selectedOption.value)}/></FormField>;

export default function AppConfigRollout({request,region,lock}) {
  const {t}=useLocale(),alive=useRef(true),active=useRef(null);
  const [lists,setLists]=useState({apps:[],envs:[],profiles:[],strategies:[]});
  const [pick,setPick]=useState({app:'',env:'',profile:''});
  const [data,setData]=useState({versions:[],deployments:[],detail:null});
  const [form,setForm]=useState({content:'',contentType:'application/json',label:'',strategy:'',version:'',description:''});
  const [state,setState]=useState({busy:false,error:'',notice:'',violations:null});
  useEffect(()=>{alive.current=true;return ()=>{alive.current=false;active.current?.abort()}},[]);
  async function run(write,task) {
    const release=write?lock():null;
    if(write&&!release)return;
    active.current?.abort();
    const controller=new AbortController();active.current=controller;
    setState(s=>({...s,busy:true,error:'',notice:'',violations:null}));
    try {
      const notice=await task(r=>call(request,region,controller.signal,r),controller.signal);
      if(alive.current&&active.current===controller)setState(s=>({...s,busy:false,notice:notice||''}));
    } catch(error) {
      if(alive.current&&active.current===controller&&error.name!=='AbortError')setState(s=>({...s,busy:false,error:error.message}));
    } finally {release?.()}
  }
  async function items(send,path,field) {
    const result=await send({path,method:'GET',headers:{}});
    if(!result.ok)throw fail(result);
    return Array.isArray(result.body[field])?result.body[field]:[];
  }
  const {app,env,profile}=pick;
  async function readScope(send,scope) {
    const versions=scope.app&&scope.profile?await items(send,hostedVersionsRequest(scope.app,scope.profile).path,'Items'):[];
    const deployments=scope.app&&scope.env?await items(send,deploymentsRequest(scope.app,scope.env).path,'Items'):[];
    setData(d=>({versions:hostedVersionRows(versions),deployments:deploymentRows(deployments),detail:d.detail&&deployments.some(x=>x.DeploymentNumber===d.detail.number)?d.detail:null}));
  }
  async function readLists(send) {
    const [apps,strategies]=[await items(send,'/applications?max_results=50','Items'),await items(send,'/deploymentstrategies?max_results=50','Items')];
    setLists(l=>({...l,apps,strategies}));
    if(!form.strategy&&strategies[0])setForm(f=>({...f,strategy:strategies[0].Id}));
  }
  useEffect(()=>{run(false,readLists)},[region]);
  function choose(next) {
    setPick(next);setData({versions:[],deployments:[],detail:null});
    run(false,async send=>{
      const envs=next.app?await items(send,'/applications/'+encodeURIComponent(next.app)+'/environments?max_results=50','Items'):[];
      const profiles=next.app?await items(send,'/applications/'+encodeURIComponent(next.app)+'/configurationprofiles?max_results=50','Items'):[];
      setLists(l=>({...l,envs,profiles}));
      await readScope(send,next);
    });
  }
  const refresh=()=>run(false,async send=>{await readLists(send);await readScope(send,pick);if(data.detail)await showDetail(send,data.detail.number)});
  async function showDetail(send,number) {
    const result=await send(deploymentRequest(app,env,number));
    if(!result.ok)throw fail(result);
    setData(d=>({...d,detail:{number,state:result.body.State,rows:eventLogRows(result.body)}}));
  }
  const mutate=(build,done)=>run(true,async send=>{
    const result=await send(build());
    if(!result.ok)throw fail(result);
    await readScope(send,pick);
    return done;
  });
  const version=Number(form.version);
  const validate=()=>run(false,async send=>{
    const result=await send(validateRequest(app,profile,version));
    if(result.ok)return t('Configuration version is valid.','設定バージョンは有効です。');
    const rows=validationRows(result.body);
    if(!rows)throw fail(result);
    setState(s=>({...s,violations:rows}));
    return '';
  });
  const text=(key,label,extra={})=><FormField label={label}><Input value={form[key]} disabled={state.busy} onChange={e=>setForm({...form,[key]:e.detail.value})} {...extra}/></FormField>;
  const scoped=app&&profile;
  return <Container header={<Header variant="h2" actions={<Button disabled={state.busy} onClick={refresh}>{t('Refresh rollout','ロールアウトを更新')}</Button>}>{t('Hosted configuration rollout','ホスト型設定のロールアウト')}</Header>}>
    <SpaceBetween size="m">
      {state.error&&<Alert type="error">{state.error}</Alert>}
      {state.notice&&<Alert type="success">{state.notice}</Alert>}
      {state.violations&&<Table variant="embedded" ariaLabels={{tableLabel:t('Validation violations','検証エラー')}} items={state.violations} trackBy={(r,)=>r.location+r.reason}
        header={<Header variant="h3">{t('Configuration is invalid','設定が無効です')}</Header>} empty={t('No details','詳細なし')}
        columnDefinitions={[{id:'type',header:t('Type','タイプ'),cell:r=>r.type},{id:'location',header:t('Location','場所'),cell:r=>r.location},
          {id:'constraint',header:t('Constraint','制約'),cell:r=>r.constraint},{id:'reason',header:t('Reason','理由'),cell:r=>r.reason},{id:'value',header:t('Value','値'),cell:r=>r.value}]}/>}
      <Pick label={t('Application','アプリケーション')} values={options(lists.apps,r=>r.Name)} value={app} disabled={state.busy} change={a=>choose({app:a,env:'',profile:''})}/>
      {app&&<Pick label={t('Environment','環境')} values={options(lists.envs,r=>r.Name)} value={env} disabled={state.busy} change={e=>choose({...pick,env:e})}/>}
      {app&&<Pick label={t('Configuration profile','設定プロファイル')} values={options(lists.profiles,r=>r.Name)} value={profile} disabled={state.busy} change={p=>choose({...pick,profile:p})}/>}
      {scoped&&<>
        <Table variant="embedded" ariaLabels={{tableLabel:t('Hosted configuration versions','ホスト型設定バージョン')}} items={data.versions} trackBy="version"
          header={<Header variant="h3">{t('Hosted configuration versions','ホスト型設定バージョン')}</Header>} empty={t('No versions','バージョンはありません')}
          columnDefinitions={[{id:'v',header:t('Version','バージョン'),cell:r=>r.version},{id:'l',header:t('Label','ラベル'),cell:r=>r.label||'-'},
            {id:'c',header:t('Content type','コンテンツタイプ'),cell:r=>r.contentType},{id:'d',header:t('Description','説明'),cell:r=>r.description||'-'}]}/>
        <FormField label={t('Configuration content','設定内容')}><Textarea value={form.content} rows={5} disabled={state.busy} onChange={e=>setForm({...form,content:e.detail.value})}/></FormField>
        {text('contentType',t('Content type','コンテンツタイプ'))}
        {text('label',t('Version label (optional)','バージョンラベル (任意)'))}
        <Button disabled={state.busy||!form.content||!form.contentType} onClick={()=>mutate(()=>createVersionRequest(app,profile,form),t('Version created.','バージョンを作成しました。'))}>{t('Create version','バージョンを作成')}</Button>
        {text('version',t('Configuration version','設定バージョン'),{inputMode:'numeric'})}
        <SpaceBetween direction="horizontal" size="s">
          <Button disabled={state.busy||!Number.isInteger(version)||version<1} onClick={validate}>{t('Validate','検証')}</Button>
        </SpaceBetween>
      </>}
      {app&&env&&<>
        <Table variant="embedded" ariaLabels={{tableLabel:t('Deployments','デプロイ')}} items={data.deployments} trackBy="number"
          header={<Header variant="h3">{t('Deployments','デプロイ')}</Header>} empty={t('No deployments','デプロイはありません')}
          columnDefinitions={[{id:'n',header:'#',cell:r=><Button variant="inline-link" disabled={state.busy} onClick={()=>run(false,send=>showDetail(send,r.number))}>{r.number}</Button>},
            {id:'v',header:t('Version','バージョン'),cell:r=>r.version},{id:'s',header:t('State','状態'),cell:r=>r.state},{id:'p',header:t('Progress','進捗'),cell:r=>r.percentage},
            {id:'st',header:t('Started','開始'),cell:r=>r.startedAt},{id:'en',header:t('Completed','完了'),cell:r=>r.completedAt},
            {id:'a',header:t('Actions','アクション'),cell:r=>r.state==='DEPLOYING'||r.state==='BAKING'?<SpaceBetween direction="horizontal" size="xs">
              <Button disabled={state.busy} onClick={()=>mutate(()=>stopDeploymentRequest(app,env,r.number,false),t('Deployment stopped.','デプロイを停止しました。'))}>{t('Stop','停止')}</Button>
              <Button disabled={state.busy} onClick={()=>mutate(()=>stopDeploymentRequest(app,env,r.number,true),t('Deployment stopped and reverted.','デプロイを停止して元に戻しました。'))}>{t('Stop with revert','元に戻して停止')}</Button>
            </SpaceBetween>:'-'}]}/>
        {data.detail&&<Table variant="embedded" ariaLabels={{tableLabel:t('Deployment events','デプロイイベント')}} items={data.detail.rows} trackBy={r=>r.occurredAt+r.type}
          header={<Header variant="h3">{t('Deployment events','デプロイイベント')+' #'+data.detail.number+' ('+data.detail.state+')'}</Header>} empty={t('No events','イベントはありません')}
          columnDefinitions={[{id:'t',header:t('Event','イベント'),cell:r=>r.type},{id:'b',header:t('Triggered by','トリガー'),cell:r=>r.triggeredBy},
            {id:'d',header:t('Description','説明'),cell:r=>r.description||'-'},{id:'o',header:t('Occurred','発生時刻'),cell:r=>r.occurredAt}]}/>}
        {scoped&&<>
          <Pick label={t('Deployment strategy','デプロイ戦略')} values={options(lists.strategies,r=>r.Name)} value={form.strategy} disabled={state.busy} change={strategy=>setForm({...form,strategy})}/>
          {text('description',t('Deployment description (optional)','デプロイの説明 (任意)'))}
          <Button variant="primary" disabled={state.busy||!form.strategy||!Number.isInteger(version)||version<1}
            onClick={()=>mutate(()=>startDeploymentRequest(app,env,{strategy:form.strategy,profile,version,description:form.description}),t('Deployment started.','デプロイを開始しました。'))}>{t('Start deployment','デプロイを開始')}</Button>
        </>}
      </>}
    </SpaceBetween>
  </Container>;
}
