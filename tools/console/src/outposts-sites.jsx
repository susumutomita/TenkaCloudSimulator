import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {useLocale} from './i18n.jsx';
import {ADDRESS_FIELDS, ADDRESS_TYPES, addressBody, addressPath, errorMessage, formValues, missingRequired, readBody, validSiteId} from './outposts-sites.mjs';

export default function OutpostsSites({region,request,onPending}) {
  const {t} = useLocale();
  const [siteId,setSiteId] = useState('');
  const [type,setType] = useState(ADDRESS_TYPES[0]);
  const [values,setValues] = useState({});
  const [feedback,setFeedback] = useState(null);
  const [busy,setBusy] = useState(false);
  const active = useRef(null);
  useEffect(()=>()=>{if(active.current){active.current.abort();active.current=null;onPending(false);}},[]);
  async function send(mode) {
    if(active.current) return;
    const controller = new AbortController();
    active.current=controller;setBusy(true);onPending(true);setFeedback(null);
    try {
      const response = await request(addressPath(siteId,mode==='get'?type:''), {method:mode==='get'?'GET':'PUT',signal:controller.signal,
        headers:{'X-Simulator-Service':'outposts','X-Simulator-Region':region,...(mode==='put'&&{'Content-Type':'application/json'})},
        ...(mode==='put'&&{body:JSON.stringify(addressBody(type,values))})});
      const body = readBody(await response.text());
      if(!response.ok||body.unreadable) throw Error(errorMessage(response.status,body));
      if(active.current!==controller) return;
      if(mode==='get') setValues(formValues(body.Address));
      setFeedback({type:'success',message:mode==='get'?t('Loaded','読み込みました'):t('Saved','保存しました')});
    } catch(error) {
      if(active.current!==controller) return;
      if(mode==='get') setValues({});
      setFeedback({type:'error',message:error.message});
    } finally {
      if(active.current===controller){active.current=null;setBusy(false);onPending(false);}
    }
  }
  const missing = missingRequired(values);
  return <Container header={<Header variant="h2" description={t('Addresses are stored as typed; they are not verified and nothing is shipped.','住所は入力どおりに保存されます。検証や出荷は行われません。')}>{t('Site address','サイトの住所')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Site ID or ARN','サイト ID または ARN')} errorText={siteId&&!validSiteId(siteId)?t('Use an os- identifier or a site ARN.','os- で始まる ID またはサイトの ARN を指定してください。'):undefined}>
        <Input value={siteId} disabled={busy} onChange={({detail})=>setSiteId(detail.value)}/></FormField>
      <FormField label={t('Address type','住所の種類')}><Select disabled={busy} selectedOption={{value:type,label:type}}
        options={ADDRESS_TYPES.map(v=>({value:v,label:v}))} onChange={({detail})=>{setValues({});setFeedback(null);setType(detail.selectedOption.value);}}/></FormField>
      <Button disabled={busy||!validSiteId(siteId)} onClick={()=>send('get')}>{t('Load saved address','保存済みの住所を読み込む')}</Button>
      {ADDRESS_FIELDS.map(([key,en,ja,required])=><FormField key={key} label={t(en,ja)} constraintText={required?undefined:t('Optional','任意')}>
        <Input value={values[key]||''} disabled={busy} onChange={({detail})=>setValues(current=>({...current,[key]:detail.value}))}/></FormField>)}
      <Button variant="primary" disabled={busy||!validSiteId(siteId)||missing.length>0} onClick={()=>send('put')}>{t('Replace address','住所を置き換える')}</Button>
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
