import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import Link from '@cloudscape-design/components/link';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {deactivateTrainingKey,iamTrainingKeys,iamTrainingUsers} from './iam-client.js';

export default function IAMTrainingUsers({request,onBack,onSaving}) {
 const {t}=useLocale();
 const [users,setUsers]=useState([]),[user,setUser]=useState(null),[keys,setKeys]=useState([]);
 const [busy,setBusy]=useState(false),[pending,setPending]=useState(null),[error,setError]=useState('');
 const active=useRef(null);
 async function perform(read,apply){
  if(active.current)return;
  const controller=new AbortController();
  active.current=controller;
  setBusy(true);
  setError('');
  onSaving(true);
  try {
   const result=await read(controller.signal);
   if(!controller.signal.aborted)apply(result);
  } catch {
   if(!controller.signal.aborted)setError(t('Could not verify IAM inventory. Refresh and try again.','IAMの状態を確認できませんでした。更新してからやり直してください。'));
  } finally {
   if(active.current===controller){active.current=null;setBusy(false);onSaving(false);}
  }
 }
 useEffect(()=>{
  void perform(signal=>iamTrainingUsers(request,signal),setUsers);
  return ()=>{const run=active.current;active.current=null;run?.abort();onSaving(false);};
 },[request]);
 function open(name){
  setUser(name);setKeys([]);
  void perform(signal=>iamTrainingKeys(request,name,signal),setKeys);
 }
 function back(){
  if(busy)return;
  if(!user){onBack();return;}
  setUser(null);setKeys([]);setError('');
  void perform(signal=>iamTrainingUsers(request,signal),setUsers);
 }
 function confirm(){
  if(!pending || !user)return;
  void perform(signal=>deactivateTrainingKey(request,user,pending,signal),saved=>{
   setKeys(saved);setPending(null);
  });
 }
 return <SpaceBetween size="l">
  <Button disabled={busy} onClick={back}>{user?t('Users','ユーザー'):t('Roles','ロール')}</Button>
  <Alert>{t('These records are for defensive training. The IDs cannot authenticate.','防御演習用の記録です。これらのIDで認証することはできません。')}</Alert>
  {error && <Alert type="error">{error}</Alert>}
  {user ? <Table key={user} loading={busy} trackBy="id" items={keys}
   header={<Header variant="h1" description={t('Access keys','アクセスキー')}>{user} · {t('Security credentials','セキュリティ認証情報')}</Header>}
   columnDefinitions={[
    {id:'key',header:t('Access key ID','アクセスキーID'),cell:item=><code>{item.id}</code>},
    {id:'status',header:t('Status','状態'),cell:item=>item.status==='Inactive'?t('Inactive','無効'):t('Active','有効')},
    {id:'action',header:t('Actions','操作'),cell:item=><Button disabled={busy||item.status!=='Active'} onClick={()=>setPending(item.id)}>{t('Deactivate','無効化')}</Button>},
   ]}/> : <Table loading={busy} trackBy="name" items={users}
   header={<Header variant="h1">{t('Users','ユーザー')}</Header>}
   columnDefinitions={[{id:'name',header:t('User name','ユーザー名'),cell:item=><Link href="#/iam" onFollow={event=>{event.preventDefault();if(!busy)open(item.name);}}>{item.name}</Link>}]}/>}
  <Modal visible={pending!==null} onDismiss={()=>{if(!busy)setPending(null);}} header={t('Deactivate access key','アクセスキーを無効化')}
   footer={<SpaceBetween direction="horizontal" size="xs">
    <Button disabled={busy} onClick={()=>setPending(null)}>{t('Cancel','キャンセル')}</Button>
    <Button loading={busy} variant="primary" onClick={confirm}>{t('Deactivate','無効化')}</Button>
   </SpaceBetween>}>
   <code>{pending}</code>
  </Modal>
 </SpaceBetween>;
}
