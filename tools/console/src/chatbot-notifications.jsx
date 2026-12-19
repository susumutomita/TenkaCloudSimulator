import React,{useLayoutEffect,useMemo,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {createLoader} from './chatbot-notifications.mjs';

// Reads the notifications an Amazon Chime webhook configuration received from
// local SNS topics, through the team operator's simulator endpoint.
export default function ChatbotNotifications({request}) {
  const {t}=useLocale();
  const [name,setName]=useState('');
  const [state,setState]=useState({name:'',busy:false,error:'',page:null});
  const loader=useMemo(()=>createLoader(request,setState),[request]);
  useLayoutEffect(()=>()=>loader.cancel(),[loader]);
  const {busy,error,page}=state;
  const shown=state.name===name.trim();
  return <Container header={<Header variant="h2" description={t('Messages published to the SNS topics of a configuration are recorded here. Nothing is posted to Amazon Chime.','構成の SNS トピックに発行されたメッセージをここに記録します。Amazon Chime には何も投稿しません。')}>{t('Local chat notifications','ローカルのチャット通知')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Configuration name','構成名')} description={t('The ConfigurationName of an Amazon Chime webhook configuration','Amazon Chime Webhook 構成の ConfigurationName')}>
        <Input value={name} onChange={e=>{setName(e.detail.value);loader.cancel();setState({name:'',busy:false,error:'',page:null})}} onKeyDown={e=>{if(e.detail.key==='Enter'&&!busy)loader.load(name.trim())}}/>
      </FormField>
      <Button variant="primary" disabled={busy||!name.trim()} onClick={()=>loader.load(name.trim())}>{t('Load notifications','通知を読み込む')}</Button>
      {shown&&error&&<Alert type="error" header={t('Notifications were not read','通知を読み込めませんでした')}>{error}</Alert>}
      {shown&&page&&<Table loading={busy} loadingText={t('Loading','読み込み中')} trackBy="id" items={page.rows}
        ariaLabels={{tableLabel:t('Local chat notifications','ローカルのチャット通知')}}
        header={<Header counter={'('+page.rows.length+(page.truncated?'+':'')+')'} description={page.truncated?t('Only the newest 100 are shown.','新しい 100 件だけを表示しています。'):undefined}>{t('Received notifications','受信した通知')}</Header>}
        empty={<Box>{t('No notification has been received.','受信した通知はありません。')}</Box>}
        columnDefinitions={[
          {id:'published',header:t('Published','発行日時'),minWidth:200,cell:r=>r.published},
          {id:'topic',header:t('SNS topic','SNS トピック'),minWidth:240,cell:r=><code>{r.topic}</code>},
          {id:'subject',header:t('Subject','件名'),minWidth:140,cell:r=>r.subject||'-'},
          {id:'message',header:t('Message','メッセージ'),minWidth:240,cell:r=>r.message}]}/>}
    </SpaceBetween>
  </Container>;
}
