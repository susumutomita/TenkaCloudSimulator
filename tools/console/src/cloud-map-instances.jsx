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

export default function CloudMapInstances({request,region,service,t,write}) {
  const [items,setItems]=useState([]),[namespace,setNamespace]=useState('');
  const [filter,setFilter]=useState('ALL'),[id,setId]=useState(''),[attributes,setAttributes]=useState('{}');
  const [refresh,setRefresh]=useState(0),[busy,setBusy]=useState(false),[loading,setLoading]=useState(true);
  const [error,setError]=useState(''),[notice,setNotice]=useState('');
  const mutation=useRef(null);
  useEffect(()=>()=>mutation.current?.abort(),[]);
  async function call(operation,input,signal) {
    const response=await request('/',{method:'POST',signal,redirect:'error',
      headers:{'Content-Type':'application/x-amz-json-1.1','X-Simulator-Region':region,'X-Amz-Target':'Route53AutoNaming_v20170314.'+operation},
      body:JSON.stringify(input)});
    const data=await response.json();
    if(!response.ok)throw Error(data.Message||data.message||data.__type||String(response.status));
    return data;
  }
  useEffect(()=>{
    const controller=new AbortController();
    setItems([]);setNamespace('');setError('');setLoading(true);
    (async()=>{
      const ns=await call('GetNamespace',{Id:service.NamespaceId},controller.signal);
      const name=ns.Namespace.Properties.HttpProperties.HttpName;
      const data=await call('DiscoverInstances',{NamespaceName:name,ServiceName:service.Name,HealthStatus:filter,MaxResults:100},controller.signal);
      if(!controller.signal.aborted){setNamespace(name);setItems(data.Instances)}
    })().catch(e=>{if(!controller.signal.aborted)setError(e.message)}).finally(()=>{if(!controller.signal.aborted)setLoading(false)});
    return ()=>controller.abort();
  },[service.Id,service.NamespaceId,service.Name,region,request,filter,refresh]);
  async function change(operation,parameters) {
    if(mutation.current)return;
    const end=write();if(!end)return;
    const controller=new AbortController();mutation.current=controller;setBusy(true);setError('');setNotice('');
    try{
      const response=await call(operation,{ServiceId:service.Id,...parameters},controller.signal);
      if(response.OperationId){
        const result=await call('GetOperation',{OperationId:response.OperationId},controller.signal);
        if(result.Operation.Status!=='SUCCESS')throw Error(result.Operation.Status);
      }
      if(!controller.signal.aborted){
        setNotice(operation==='UpdateInstanceCustomHealthStatus'?t('Health update accepted. Refresh after 30 seconds.','ヘルス状態を受け付けました。30秒後に更新してください。'):t('Instance membership updated.','インスタンスの登録状態を更新しました。'));
        if(operation==='RegisterInstance')setId('');
        setRefresh(x=>x+1);
      }
    }catch(e){if(!controller.signal.aborted)setError(e.message)}
    finally{mutation.current=null;if(!controller.signal.aborted)setBusy(false);end()}
  }
  function register(){
    let attrs;
    try{attrs=JSON.parse(attributes);if(!attrs||Array.isArray(attrs)||typeof attrs!=='object'||Object.values(attrs).some(v=>typeof v!=='string'))throw Error(t('Enter a JSON object with string values.','値を文字列にしたJSONオブジェクトを入力してください。'));}
    catch(e){setError(e.message);return}
    change('RegisterInstance',{InstanceId:id,Attributes:attrs,CreatorRequestId:crypto.randomUUID()});
  }
  return <Container header={<Header variant="h2">{t('Service instances','サービスインスタンス')}</Header>}>
    <SpaceBetween size="m">
      {error&&<Alert type="error">{error}</Alert>}{notice&&<Alert type="success">{notice}</Alert>}
      <FormField label={t('Discovery health filter','検出時のヘルス状態')}><Select disabled={busy} selectedOption={{value:filter,label:filter}}
        options={['ALL','HEALTHY','UNHEALTHY','HEALTHY_OR_ELSE_ALL'].map(v=>({value:v,label:v}))}
        onChange={e=>setFilter(e.detail.selectedOption.value)}/></FormField>
      <Table loading={loading} items={items} ariaLabels={{tableLabel:t('Discovered instances','検出したインスタンス')}}
        empty={t('No matching instances','一致するインスタンスはありません')}
        columnDefinitions={[
          {id:'id',header:t('Instance ID','インスタンス ID'),cell:o=>o.InstanceId,isRowHeader:true},
          {id:'health',header:t('Health','ヘルス状態'),cell:o=>o.HealthStatus},
          {id:'attrs',header:t('Attributes','属性'),cell:o=>JSON.stringify(o.Attributes)},
          {id:'actions',header:t('Actions','操作'),cell:o=><SpaceBetween direction="horizontal" size="xs">
            {service.HealthCheckCustomConfig&&<Button disabled={busy} onClick={()=>change('UpdateInstanceCustomHealthStatus',{InstanceId:o.InstanceId,Status:o.HealthStatus==='HEALTHY'?'UNHEALTHY':'HEALTHY'})}>{o.HealthStatus==='HEALTHY'?t('Mark unhealthy','異常に設定'):t('Mark healthy','正常に設定')}</Button>}
            <Button disabled={busy} onClick={()=>change('DeregisterInstance',{InstanceId:o.InstanceId})}>{t('Deregister','登録解除')}</Button></SpaceBetween>}
        ]}/>
      <Button disabled={busy||loading} onClick={()=>setRefresh(x=>x+1)}>{t('Refresh discovery','検出結果を更新')}</Button>
      <FormField label={t('Instance ID','インスタンス ID')}><Input value={id} disabled={busy} onChange={e=>setId(e.detail.value)}/></FormField>
      <FormField label={t('Instance attributes (JSON)','インスタンス属性（JSON）')}><Textarea value={attributes} rows={3} disabled={busy} onChange={e=>setAttributes(e.detail.value)}/></FormField>
      <Button variant="primary" disabled={!id||!namespace||busy} onClick={register}>{t('Register instance','インスタンスを登録')}</Button>
    </SpaceBetween>
  </Container>;
}
