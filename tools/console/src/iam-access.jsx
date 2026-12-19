import React,{useEffect,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {allManagedPages,iamAccessKeyPage,iamUserPage,updateIAMAccessKey} from './iam-client.js';

export default function IAMAccessView({request,onBack}){
 const {t}=useLocale();
 const [user,setUser]=useState(null),[items,setItems]=useState([]),[error,setError]=useState('');
 const [busy,setBusy]=useState(true),[pending,setPending]=useState(false),[revision,setRevision]=useState(0);
 useEffect(()=>{
  const controller=new AbortController();
  setItems([]);setError('');setBusy(true);
  const page=(marker)=>user?iamAccessKeyPage(request,user.UserName,marker,controller.signal):iamUserPage(request,marker,controller.signal);
  allManagedPages(page).then((rows)=>{if(!controller.signal.aborted)setItems(rows)})
   .catch((e)=>{if(!controller.signal.aborted)setError(e.message)})
   .finally(()=>{if(!controller.signal.aborted)setBusy(false)});
  return ()=>controller.abort();
 },[request,user,revision]);
 async function update(item){
  setError('');setPending(true);
  try {
   await updateIAMAccessKey(request,user.UserName,item.AccessKeyId,item.Status==='Active'?'Inactive':'Active');
   setRevision((v)=>v+1);
  } catch(e) {setError(e.message)}
  finally {setPending(false)}
 }
 const title=user?t("Security credentials","セキュリティ認証情報"):t("Users","ユーザー");
 return <SpaceBetween size="m">
  <Button disabled={pending} onClick={()=>user?setUser(null):onBack()}>{user?t("Back to users","ユーザー一覧へ"):t("Back to IAM","IAMへ戻る")}</Button>
  {error&&<Alert type="error">{error}</Alert>}
  {user&&<Header variant="h1">{user.UserName}</Header>}
  {user?<Table trackBy="AccessKeyId" items={items} loading={busy} header={<Header description={title}>{t("Access keys","アクセスキー")}</Header>} empty={t("No access keys","アクセスキーなし")} columnDefinitions={[
   {id:"id",header:t("Access key ID","アクセスキーID"),cell:(item)=>item.AccessKeyId},
   {id:"status",header:t("Status","ステータス"),cell:(item)=>item.Status==="Active"?t("Active","有効"):t("Inactive","無効")},
   {id:"created",header:t("Created","作成日時"),cell:(item)=>item.CreateDate},
   {id:"actions",header:t("Actions","アクション"),cell:(item)=><Button disabled={busy||pending} onClick={()=>update(item)}>{item.Status==="Active"?t("Deactivate","無効化"):t("Activate","有効化")}</Button>},
  ]}/>:<Table trackBy="UserName" items={items} loading={busy} header={<Header>{title}</Header>} empty={t("No users","ユーザーなし")} columnDefinitions={[
   {id:"name",header:t("User name","ユーザー名"),cell:(item)=><Button variant="inline-link" onClick={()=>setUser(item)}>{item.UserName}</Button>},
   {id:"arn",header:"ARN",cell:(item)=>item.Arn},
  ]}/>}
 </SpaceBetween>
}
