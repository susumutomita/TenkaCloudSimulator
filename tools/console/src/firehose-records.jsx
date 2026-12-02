import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Textarea from '@cloudscape-design/components/textarea';

const operations=['PutRecord','PutRecordBatch'].map(value=>({label:value,value}));
function record(text){
  const bytes=new TextEncoder().encode(text);
  if(bytes.length>65536)throw Error('64 KiB');
  let binary='';
  for(const byte of bytes)binary+=String.fromCharCode(byte);
  return {Data:btoa(binary)};
}

export default function FirehoseRecords({service,stream,region,request,t,busy,write}){
  const [operation,setOperation]=useState(operations[0]),[value,setValue]=useState('');
  const [result,setResult]=useState(null),[error,setError]=useState('');
  const alive=useRef(true);
  useEffect(()=>()=>{alive.current=false},[]);
  const change=action=>{action();setResult(null);setError('')};
  async function send(){
    const release=write();if(!release)return;
    setError('');setResult(null);
    try{
      let payload={DeliveryStreamName:stream};
      if(operation.value==='PutRecord')payload.Record=record(value);
      else{
        const rows=value.split('\n');
        if(rows.length>32)throw Error(t('A batch accepts up to 32 records.','一括送信できるレコードは32件までです。'));
        payload.Records=rows.map(record);
      }
      const response=await request('/',{method:'POST',headers:{'Content-Type':'application/x-amz-json-1.1','X-Amz-Target':service.targetPrefix+'.'+operation.value,'X-Simulator-Region':region},body:JSON.stringify(payload)});
      const data=await response.json();
      if(!alive.current)return;
      if(!response.ok||data.__type)throw Error(data.message||data.__type||String(response.status));
      const entries=data.RequestResponses||[data];
      setResult(entries.map(entry=>entry.RecordId||entry.ErrorCode));
    }catch(ex){if(alive.current)setError(ex.message==='64 KiB'?t('Each record accepts up to 64 KiB.','各レコードは64 KiBまでです。'):ex.message)}
    finally{release()}
  }
  const batch=operation.value==='PutRecordBatch';
  return <Container header={<Header variant="h2">{t('Send stream records','ストリームにレコードを送信')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Firehose operation','Firehose 操作')} controlId="firehose-operation"><Select options={operations} selectedOption={operation} disabled={busy} onChange={e=>change(()=>setOperation(e.detail.selectedOption))}/></FormField>
      <FormField label={batch?t('Records (one per line)','レコード (1行につき1件)'):t('Record text','レコード本文')} controlId="firehose-data"><Textarea value={value} disabled={busy} rows={3} onChange={e=>change(()=>setValue(e.detail.value))}/></FormField>
      <Button disabled={busy} onClick={send}>{t('Send records','レコードを送信')}</Button>
      {error&&<Alert type="error">{error}</Alert>}
      {result&&<SpaceBetween size="xs"><Header variant="h3">{t('Accepted record IDs','受理したレコード ID')}</Header>{result.map((id,i)=><code key={i}>{id}</code>)}</SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
