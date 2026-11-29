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

const types=['DOUBLE','BIGINT','BOOLEAN','VARCHAR'].map(value=>({label:value,value}));

export default function TimestreamRecords({table,region,request,busy,write,t}) {
 const [measure,setMeasure]=useState('');
 const [value,setValue]=useState('');
 const [type,setType]=useState(types[0]);
 const [result,setResult]=useState(null);
 const [notice,setNotice]=useState('');
 const [error,setError]=useState('');
 const [working,setWorking]=useState(false);
 const active=useRef(null);
 useEffect(()=>()=>active.current?.abort(),[]);
 const disabled=busy||working;
 async function call(operation,input,signal) {
  const response=await request('/',{method:'POST',signal,headers:{'Content-Type':'application/x-amz-json-1.0','X-Amz-Target':'Timestream_20181101.'+operation,'X-Simulator-Region':region},body:JSON.stringify(input)});
  const body=await response.json();
  if(!response.ok)throw Error(body.RejectedRecords?.[0]?.Reason||body.Message||body.message||response.statusText);
  return body;
 }
 async function operate(put=false) {
  if(disabled||active.current)return;
  const finish=put?write():null;if(put&&!finish)return;
  const controller=new AbortController();active.current=controller;setWorking(true);setError('');setNotice('');
  try{
   if(put){
    const res=await call('WriteRecords',{DatabaseName:table.DatabaseName,TableName:table.TableName,Records:[{MeasureName:measure,MeasureValue:value,MeasureValueType:type.value,Time:String(Date.now()),TimeUnit:'MILLISECONDS'}]},controller.signal);
    if(!controller.signal.aborted){setNotice(t('Records written','書き込んだレコード数')+' '+res.RecordsIngested.Total);setResult(null)}
   }else{
    const query='SELECT time, measure_name, measure_value::'+type.value.toLowerCase()+' FROM "'+table.DatabaseName+'"."'+table.TableName+'" ORDER BY time DESC LIMIT 128';
    const res=await call('Query',{QueryString:query,MaxRows:128},controller.signal);
    if(!controller.signal.aborted)setResult(res);
   }
  }catch(e){if(!controller.signal.aborted)setError(e.message)}
  finally{if(active.current===controller)active.current=null;if(!controller.signal.aborted)setWorking(false);finish?.()}
 }
 return <Container header={<Header variant="h2">{t('Time-series records','時系列レコード')}</Header>}>
  <SpaceBetween size="s">
   <FormField label={t('Measure name','測定名')} controlId="ts-measure"><Input controlId="ts-measure" value={measure} disabled={disabled} onChange={e=>setMeasure(e.detail.value)}/></FormField>
   <FormField label={t('Measure type','測定値の型')} controlId="ts-type"><Select controlId="ts-type" options={types} selectedOption={type} disabled={disabled} onChange={e=>{setType(e.detail.selectedOption);setResult(null)}}/></FormField>
   <FormField label={t('Measure value','測定値')} controlId="ts-value"><Input controlId="ts-value" value={value} disabled={disabled} onChange={e=>setValue(e.detail.value)}/></FormField>
   <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={disabled||!measure||!value} onClick={()=>operate(true)}>{t('Write record','レコードを書き込む')}</Button>
    <Button disabled={disabled} onClick={()=>operate()}>{t('Query records','レコードを問い合わせる')}</Button>
   </SpaceBetween>
   {error&&<Alert type="error">{error}</Alert>}{notice&&<Alert type="success">{notice}</Alert>}
   {result&&<Table ariaLabels={{tableLabel:t('Query results','問い合わせ結果')}} columnDefinitions={result.ColumnInfo.map((column,i)=>({id:String(i),header:column.Name,cell:row=>row.Data[i].NullValue?'NULL':row.Data[i].ScalarValue}))} items={result.Rows} empty={t('No matching records','該当するレコードはありません')}/>}
  </SpaceBetween>
 </Container>;
}
