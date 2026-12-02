import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Tabs from '@cloudscape-design/components/tabs';
import {useLocale} from './i18n.jsx';

const account = [['AccountName','Account name','アカウント名',true]];
const primary = [
  ['FullName','Full name','氏名',true], ['CompanyName','Company','会社名'],
  ['AddressLine1','Address line 1','住所 1',true], ['AddressLine2','Address line 2','住所 2'],
  ['AddressLine3','Address line 3','住所 3'], ['City','City','市区町村',true],
  ['StateOrRegion','State or region','都道府県'], ['DistrictOrCounty','District or county','地区'],
  ['PostalCode','Postal code','郵便番号',true], ['CountryCode','Country code','国コード',true],
  ['PhoneNumber','Phone number','電話番号',true], ['WebsiteUrl','Website','ウェブサイト']
];
const alternate = [
  ['Name','Name','名前',true], ['Title','Title','役職',true],
  ['EmailAddress','Email address','メールアドレス',true], ['PhoneNumber','Phone number','電話番号',true]
];
const profiles = {
  account: {fields:account, get:'getAccountInformation', put:'putAccountName'},
  primary: {fields:primary, get:'getContactInformation', put:'putContactInformation', member:'ContactInformation'},
  alternate: {fields:alternate, get:'getAlternateContact', put:'putAlternateContact', member:'AlternateContact'}
};

export default function AccountProfile({region,request,onPending}) {
  const {t} = useLocale();
  const [tab,setTab] = useState('account');
  const [type,setType] = useState('OPERATIONS');
  const [values,setValues] = useState({});
  const [info,setInfo] = useState(null);
  const [feedback,setFeedback] = useState(null);
  const [busy,setBusy] = useState(false);
  const [confirm,setConfirm] = useState(false);
  const active = useRef(null);
  const binding = profiles[tab];
  const requiredMissing = binding.fields.some(([key,,,required])=>required && !values[key]?.trim());
  useEffect(()=>()=>{if(active.current){active.current.abort();active.current=null;onPending(false);}},[]);
  function reset() {setValues({});setFeedback(null);setInfo(null);setConfirm(false);}
  async function send(mode) {
    if(active.current) return;
    const controller = new AbortController();
    active.current=controller;setBusy(true);onPending(true);setFeedback(null);setConfirm(false);
    const input = tab==='alternate' ? {AlternateContactType:type} : {};
    const path = mode==='delete' ? 'deleteAlternateContact' : binding[mode];
    if(mode==='put') {
      const fields = Object.fromEntries(binding.fields.filter(([key])=>values[key]).map(([key])=>[key,values[key]]));
      if(tab==='primary') input.ContactInformation=fields;
      else Object.assign(input,fields);
    }
    try {
      const response = await request('/'+path, {method:'POST',signal:controller.signal,
        headers:{'Content-Type':'application/json','X-Simulator-Service':'account','X-Simulator-Region':region},
        body:JSON.stringify(input)});
      const body = await response.text();
      const result = body ? JSON.parse(body) : {};
      if(!response.ok) throw Error(result.message || 'HTTP '+response.status);
      if(active.current!==controller) return;
      if(mode==='get') {
        const data = binding.member ? result[binding.member] : result;
        setValues(Object.fromEntries(binding.fields.filter(([key])=>data[key]!==undefined).map(([key])=>[key,data[key]])));
        if(tab==='account') setInfo({id:result.AccountId,date:result.AccountCreatedDate});
      } else if(mode==='delete') reset();
      setFeedback({type:'success',message:mode==='get'?t('Loaded','読み込みました'):mode==='put'?t('Saved','保存しました'):t('Deleted','削除しました')});
    } catch(error) {
      if(active.current!==controller) return;
      if(mode==='get'){setValues({});setInfo(null);}
      setFeedback({type:'error',message:error.message});
    } finally {
      if(active.current===controller){active.current=null;setBusy(false);onPending(false);}
    }
  }
  return <Container header={<Header variant="h2">{t('Account settings','アカウント設定')}</Header>}>
    <SpaceBetween size="m">
      <Tabs activeTabId={tab} onChange={({detail})=>{if(!busy){reset();setTab(detail.activeTabId);}}}
        tabs={[{id:'account',label:t('Account','アカウント')},{id:'primary',label:t('Primary contact','主要連絡先')},{id:'alternate',label:t('Alternate contacts','代替連絡先')}].map(item=>({...item,disabled:busy}))}/>
      {tab==='alternate'&&<FormField label={t('Contact type','連絡先の種類')}><Select disabled={busy}
        selectedOption={{value:type,label:type}} options={['OPERATIONS','BILLING','SECURITY'].map(v=>({value:v,label:v}))}
        onChange={({detail})=>{reset();setType(detail.selectedOption.value);}}/></FormField>}
      <Button disabled={busy} onClick={()=>send('get')}>{t('Load saved settings','保存済み設定を読み込む')}</Button>
      {info && <div>{t('Account ID','アカウント ID')} {info.id}{info.date&&
        <div>{t('Created','作成日時')} <time dateTime={info.date}>{new Date(info.date).toISOString()}</time></div>}</div>}
      {binding.fields.map(([key,en,ja,required])=><FormField key={key} label={t(en,ja)}
        constraintText={required?undefined:t('Optional','任意')}><Input value={values[key]||''} disabled={busy}
        onChange={({detail})=>setValues(current=>({...current,[key]:detail.value}))}/></FormField>)}
      <SpaceBetween direction="horizontal" size="s">
        <Button variant="primary" disabled={busy||requiredMissing} onClick={()=>send('put')}>{t('Save changes','変更を保存')}</Button>
        {tab==='alternate'&&<Button disabled={busy} onClick={()=>setConfirm(true)}>{t('Delete contact','連絡先を削除')}</Button>}
      </SpaceBetween>
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={()=>setConfirm(false)} header={t('Delete alternate contact','代替連絡先を削除')}
      closeAriaLabel={t('Close','閉じる')} footer={<SpaceBetween direction="horizontal" size="s">
        <Button onClick={()=>setConfirm(false)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" onClick={()=>send('delete')}>{t('Delete','削除')}</Button></SpaceBetween>}>
      {t('Delete the saved contact for ','保存済みの次の連絡先を削除します：')+type}
    </Modal>
  </Container>;
}
