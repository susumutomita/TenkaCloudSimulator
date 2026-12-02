import React,{useEffect,useMemo,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Tabs from '@cloudscape-design/components/tabs';
import {useLocale} from './i18n.jsx';
import {applicationScalingClient, matchesChange, scheduledAction, targetSettings, trackingPolicy} from './application-autoscaling.mjs';

const rangeDefaults={minimum:'1',maximum:'10'};
const policyDefaults={name:'',namespace:'',metric:'',target:'50',scaleOut:'60',scaleIn:'60',disableIn:false};
const actionDefaults={name:'',time:'',...rangeDefaults};
const nameField=field=>row=>row[field];
function Field({label,value,change,disabled,type='text',description}) {
  return <FormField label={label} description={description}><Input type={type} value={value} disabled={disabled} onChange={({detail})=>change(detail.value)}/></FormField>;
}

export default function ApplicationAutoScaling({region,request,beginWrite}) {
  const {t}=useLocale();
  const api=useMemo(()=>applicationScalingClient(request,region),[request,region]);
  const active=useRef(null),pendingWrite=useRef(null);
  const [table,setTable]=useState(''),[direction,setDirection]=useState('read'),[view,setView]=useState(null);
  const [busy,setBusy]=useState(false),[error,setError]=useState(''),[notice,setNotice]=useState('');
  const [tab,setTab]=useState('target'),[range,setRange]=useState(rangeDefaults),[policy,setPolicy]=useState(policyDefaults);
  const [action,setAction]=useState(actionDefaults),[confirm,setConfirm]=useState(null);
  const options=[{value:'read',label:t('Read capacity','読み取り容量')},{value:'write',label:t('Write capacity','書き込み容量')}];
  useEffect(()=>()=>{active.current?.abort();pendingWrite.current?.();pendingWrite.current=null;},[api]);
  function reset() {
    active.current?.abort();active.current=null;setView(null);setError('');setNotice('');setConfirm(null);setBusy(false);
    setRange(rangeDefaults);setPolicy(policyDefaults);setAction(actionDefaults);setTab('target');
  }
  function usePolicy(row) {
    const config=row.TargetTrackingScalingPolicyConfiguration,metric=config.CustomizedMetricSpecification;
    setPolicy({name:row.PolicyName,namespace:metric.Namespace,metric:metric.MetricName,target:String(config.TargetValue),
      scaleOut:String(config.ScaleOutCooldown??0),scaleIn:String(config.ScaleInCooldown??0),disableIn:!!config.DisableScaleIn});
  }
  function publish(updated) {
    setView(updated);setRange(updated.target?{minimum:String(updated.target.MinCapacity),maximum:String(updated.target.MaxCapacity)}:rangeDefaults);
    if (updated.policies.length) usePolicy(updated.policies[0]); else setPolicy(policyDefaults);
    setAction(actionDefaults);
  }
  async function run(op,args) {
    if (pendingWrite.current || (op && !view)) return;
    let input;
    if (op) {
      try { input=args(); }
      catch(e) {setNotice('');setError(e.message);return;}
      const release=beginWrite();
      if(!release)return;
      pendingWrite.current=release;
    }
    active.current?.abort();const ctl=new AbortController();active.current=ctl;
    setBusy(true);setError('');setNotice('');setConfirm(null);
    let submitted=false;
    try {
      if(op){await api.change(view,op,input,ctl.signal);submitted=true;}
      const updated=await api.read(table.trim(),direction,ctl.signal);
      if(active.current!==ctl)return;
      publish(updated);
      if (submitted && !matchesChange(updated,op,input)) {
        setError(t('The current state differs from the change you submitted.','取得した現在の状態が送信した変更と一致しません。'));
        return;
      }
      if(submitted)setNotice(t('Change saved. The current target and table capacity are shown.','変更を保存し、最新のターゲットとテーブル容量を取得しました。'));
    } catch(e) {
      if(active.current!==ctl || ctl.signal.aborted)return;
      // Publishing can precede interrupted readback. Preserve input, then
      // require a fresh native lookup before a new mutation can be submitted.
      setView(null);setError(submitted?t('The service accepted the change, but reading the current state failed. Reload the target.','サービスは変更を受け付けましたが、最新状態を読み取れませんでした。ターゲットを再読込してください。')+' '+e.message:e.message);
    } finally {
      if(active.current===ctl){active.current=null;setBusy(false);pendingWrite.current?.();pendingWrite.current=null;}
    }
  }
  const update=(setter,key)=>value=>setter(previous=>({...previous,[key]:value}));
  const field=(label,record,setter,key,type='text',description)=> <Field label={label} value={record[key]} change={update(setter,key)} type={type} description={description} disabled={busy}/>;
  const rangeForm=(record,setter)=> <ColumnLayout columns={2}>
    {field(t('Minimum capacity','最小容量'),record,setter,'minimum','number')}{field(t('Maximum capacity','最大容量'),record,setter,'maximum','number')}
  </ColumnLayout>;
  const remove=(label,op,args)=> <Button disabled={busy} onClick={()=>setConfirm({label,op,args})}>{t('Delete','削除')}</Button>;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h1">Application Auto Scaling</Header>}>
      <SpaceBetween size="m"><ColumnLayout columns={2}>
        <Field label={t('DynamoDB table name','DynamoDB テーブル名')} value={table} disabled={busy} change={value=>{reset();setTable(value);}}/>
        <FormField label={t('Capacity dimension','容量ディメンション')}><Select selectedOption={options.find(opt=>opt.value===direction)} options={options} disabled={busy} onChange={({detail})=>{reset();setDirection(detail.selectedOption.value);}}/></FormField>
      </ColumnLayout><Button disabled={busy||!table.trim()} onClick={()=>run()}>{t('Load target','ターゲットを読み込む')}</Button></SpaceBetween>
    </Container>
    {error&&<Alert type="error">{error}</Alert>}{notice&&<Alert type="success">{notice}</Alert>}
    {view&&<Tabs activeTabId={tab} onChange={({detail})=>setTab(detail.activeTabId)} tabs={[
      {id:'target',label:t('Scalable target','スケーラブルターゲット'),content:<Container header={<Header variant="h2">{view.scope.ResourceId}</Header>}>
        <SpaceBetween size="m">
          <KeyValuePairs items={[
            {label:t('Read capacity units','読み取り容量単位'),value:view.capacity.ReadCapacityUnits},
            {label:t('Write capacity units','書き込み容量単位'),value:view.capacity.WriteCapacityUnits},
            {label:t('Registration','登録状態'),value:view.target?t('Registered','登録済み'):t('Unregistered','未登録')},
            ...(view.target?[{label:t('Current bounds','現在の範囲'),value:view.target.MinCapacity+' – '+view.target.MaxCapacity}]:[]),
          ]}/>
          {rangeForm(range,setRange)}
          <SpaceBetween size="s" direction="horizontal"><Button variant="primary" disabled={busy} onClick={()=>run('RegisterScalableTarget',()=>targetSettings(range))}>{view.target?t('Update target','ターゲットを更新'):t('Register target','ターゲットを登録')}</Button>
          {view.target&&<Button disabled={busy} onClick={()=>setConfirm({label:view.scope.ResourceId,op:'DeregisterScalableTarget',args:{}})}>{t('Deregister target','ターゲットの登録を解除')}</Button>}</SpaceBetween>
        </SpaceBetween></Container>},
      {id:'policies',label:t('Scaling policies','スケーリングポリシー'),disabled:!view.target,content:<Container header={<Header variant="h2">{t('Target tracking','ターゲット追跡')}</Header>}>
        <SpaceBetween size="m">
          <Table items={view.policies} empty={t('No scaling policies','スケーリングポリシーはありません')} columnDefinitions={[
            {id:'name',header:t('Policy name','ポリシー名'),cell:nameField('PolicyName'),isRowHeader:true},
            {id:'target',header:t('Target percentage','目標値 (%)'),cell:r=>r.TargetTrackingScalingPolicyConfiguration.TargetValue},
            {id:'delete',header:t('Actions','操作'),cell:r=>remove(r.PolicyName,'DeleteScalingPolicy',{PolicyName:r.PolicyName})},
          ]}/>
          {field(t('Policy name','ポリシー名'),policy,setPolicy,'name')}
          <ColumnLayout columns={2}>{field(t('CloudWatch namespace','CloudWatch 名前空間'),policy,setPolicy,'namespace')}{field(t('Metric name','メトリクス名'),policy,setPolicy,'metric')}</ColumnLayout>
          {field(t('Target percentage','目標値 (%)'),policy,setPolicy,'target','number')}
          <ColumnLayout columns={2}>{field(t('Scale-out cooldown (seconds)','スケールアウトのクールダウン (秒)'),policy,setPolicy,'scaleOut','number')}{field(t('Scale-in cooldown (seconds)','スケールインのクールダウン (秒)'),policy,setPolicy,'scaleIn','number')}</ColumnLayout>
          <Checkbox checked={policy.disableIn} disabled={busy} onChange={({detail})=>update(setPolicy,'disableIn')(detail.checked)}>{t('Disable scale-in','スケールインを無効化')}</Checkbox>
          <Button variant="primary" disabled={busy} onClick={()=>run('PutScalingPolicy',()=>trackingPolicy(view.table,policy))}>{t('Save policy','ポリシーを保存')}</Button>
        </SpaceBetween></Container>},
      {id:'scheduled',label:t('Scheduled actions','スケジュールされたアクション'),disabled:!view.target,content:<Container header={<Header variant="h2">{t('Scheduled actions','スケジュールされたアクション')}</Header>}>
        <SpaceBetween size="m"><Table items={view.actions} empty={t('No scheduled actions','スケジュールされたアクションはありません')} columnDefinitions={[
          {id:'name',header:t('Action name','アクション名'),cell:nameField('ScheduledActionName'),isRowHeader:true},
          {id:'time',header:t('UTC schedule','UTC スケジュール'),cell:nameField('Schedule')},
          {id:'bounds',header:t('Bounds','容量の範囲'),cell:r=>(r.ScalableTargetAction.MinCapacity??'–')+' / '+(r.ScalableTargetAction.MaxCapacity??'–')},
          {id:'delete',header:t('Actions','操作'),cell:r=>remove(r.ScheduledActionName,'DeleteScheduledAction',{ScheduledActionName:r.ScheduledActionName})},
        ]}/>
        {field(t('Action name','アクション名'),action,setAction,'name')}
        {field(t('One-time UTC date and time','一回限りの実行日時 (UTC)'),action,setAction,'time','text','YYYY-MM-DDTHH:mm:ss')}
        {rangeForm(action,setAction)}<Button variant="primary" disabled={busy} onClick={()=>run('PutScheduledAction',()=>scheduledAction(action))}>{t('Save scheduled action','スケジュールを保存')}</Button>
        </SpaceBetween></Container>},
      {id:'activities',label:t('Scaling activities','スケーリングアクティビティ'),disabled:!view.target,content:<Table items={view.activities} empty={t('No scaling activities','スケーリングアクティビティはありません')} columnDefinitions={[
        {id:'id',header:t('Activity ID','アクティビティ ID'),cell:nameField('ActivityId'),isRowHeader:true},
        {id:'status',header:t('Status','ステータス'),cell:nameField('StatusCode')},
        {id:'description',header:t('Description','説明'),cell:nameField('Description')},
      ]}/>},
    ]}/>}
    {confirm&&<Modal visible header={confirm.op==='DeregisterScalableTarget'?t('Deregister target','ターゲットの登録を解除'):t('Delete','削除')} closeAriaLabel={t('Close','閉じる')} onDismiss={()=>setConfirm(null)}
      footer={<SpaceBetween size="s" direction="horizontal"><Button onClick={()=>setConfirm(null)}>{t('Cancel','キャンセル')}</Button><Button variant="primary" onClick={()=>run(confirm.op,()=>confirm.args)}>{t('Confirm','確定')}</Button></SpaceBetween>}>
      {confirm.label}{confirm.op==='DeregisterScalableTarget'&&<p>{t('The associated policies and schedules will be removed. The DynamoDB table keeps its current capacity.','関連するポリシーとスケジュールを削除します。DynamoDB テーブルは現在の容量を保持します。')}</p>}
    </Modal>}
  </SpaceBetween>;
}
