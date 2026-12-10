import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {pageInput, ramCall, recordToken, validPrincipal, when} from './ram-sharing.mjs';

function Pages({operation, member, base, region, request, revision, columns, empty, label, onError}) {
  const {t} = useLocale();
  const [index,setIndex] = useState(0);
  const [tokens,setTokens] = useState([undefined]);
  const [rows,setRows] = useState([]);
  const [loading,setLoading] = useState(true);
  useEffect(()=>{setIndex(0);setTokens([undefined]);},[revision,base.resourceShareArns?.[0]]);
  useEffect(()=>{
    const controller = new AbortController();
    setLoading(true);
    ramCall(request,region,operation,pageInput(base,tokens,index),controller.signal).then(output=>{
      setRows(output[member]);setTokens(current=>recordToken(current,index,output.nextToken));setLoading(false);onError('');
    }).catch(error=>{if(!controller.signal.aborted){setRows([]);setLoading(false);onError(error.message);}});
    return ()=>controller.abort();
  },[index,revision,region,base.resourceShareArns?.[0]]);
  return <Table loading={loading} loadingText={t('Loading','読み込み中')} items={rows} columnDefinitions={columns}
    empty={empty} header={<Header counter={'('+rows.length+')'}>{label}</Header>}
    pagination={<Pagination currentPageIndex={index+1} pagesCount={Math.max(tokens.length,index+1)}
      openEnd={tokens.length>index+1} onChange={({detail})=>setIndex(detail.currentPageIndex-1)}
      onNextPageClick={({detail})=>{if(tokens[detail.requestedPageIndex-1])setIndex(detail.requestedPageIndex-1);}}/>}/>;
}

export default function RamSharing({request, region, arn}) {
  const {t} = useLocale();
  const [principal,setPrincipal] = useState('');
  const [revision,setRevision] = useState(0);
  const [busy,setBusy] = useState(false);
  const [feedback,setFeedback] = useState(null);
  const active = useRef(null);
  useEffect(()=>()=>active.current?.abort(),[]);
  async function act(operation, input, message) {
    if(active.current) return;
    const controller = new AbortController();
    active.current=controller;setBusy(true);setFeedback(null);
    try {
      await ramCall(request,region,operation,input,controller.signal);
      if(active.current!==controller) return;
      setFeedback({type:'success',message});setRevision(n=>n+1);
    } catch(error) {
      if(active.current===controller) setFeedback({type:'error',message:error.message});
    } finally {
      if(active.current===controller){active.current=null;setBusy(false);}
    }
  }
  const shareFilter = {resourceShareArns:[arn]};
  const principals = [
    {id:'principal',header:t('Principal','プリンシパル'),minWidth:150,cell:item=>item.associatedEntity},
    {id:'status',header:t('Status','ステータス'),minWidth:130,cell:item=>item.status},
    {id:'created',header:t('Associated','関連付け日時'),minWidth:200,cell:item=>when(item.creationTime)},
    {id:'remove',header:t('Actions','操作'),minWidth:130,cell:item=><Button disabled={busy} onClick={()=>act('DisassociateResourceShare',{resourceShareArn:arn,principals:[item.associatedEntity]},t('Principal removed','プリンシパルを削除しました'))}>{t('Remove','削除')}</Button>},
  ];
  const invitations = [
    {id:'receiver',header:t('Receiver account','受信アカウント'),minWidth:150,cell:item=>item.receiverAccountId},
    {id:'status',header:t('Status','ステータス'),minWidth:130,cell:item=>item.status},
    {id:'sent',header:t('Updated','更新日時'),minWidth:200,cell:item=>when(item.invitationTimestamp)},
    {id:'answer',header:t('Actions','操作'),minWidth:220,cell:item=>item.status==='PENDING'?<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy} onClick={()=>act('AcceptResourceShareInvitation',{resourceShareInvitationArn:item.resourceShareInvitationArn},t('Invitation accepted','招待を承諾しました'))}>{t('Accept','承諾')}</Button>
      <Button disabled={busy} onClick={()=>act('RejectResourceShareInvitation',{resourceShareInvitationArn:item.resourceShareInvitationArn},t('Invitation rejected','招待を拒否しました'))}>{t('Reject','拒否')}</Button></SpaceBetween>:''},
  ];
  const [error,setError] = useState('');
  return <Container header={<Header variant="h2" description={t('Principals are 12-digit account IDs. The simulator account can answer only the invitations addressed to itself.','プリンシパルは 12 桁のアカウント ID です。シミュレーターのアカウントは自身宛ての招待にのみ応答できます。')}>{t('Principals and invitations','プリンシパルと招待')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Account ID','アカウント ID')} constraintText={t('12 digits','12 桁の数字')}>
        <SpaceBetween direction="horizontal" size="xs">
          <Input value={principal} disabled={busy} onChange={({detail})=>setPrincipal(detail.value)}/>
          <Button variant="primary" disabled={busy||!validPrincipal(principal)}
            onClick={()=>act('AssociateResourceShare',{resourceShareArn:arn,principals:[principal]},t('Principal added','プリンシパルを追加しました'))}>{t('Add principal','プリンシパルを追加')}</Button>
        </SpaceBetween>
      </FormField>
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
      {error&&<Alert type="error">{error}</Alert>}
      <Pages operation="GetResourceShareAssociations" member="resourceShareAssociations" base={{...shareFilter,associationType:'PRINCIPAL'}}
        region={region} request={request} revision={revision} columns={principals} onError={setError}
        label={t('Principals','プリンシパル')} empty={t('No principal is associated.','関連付けられたプリンシパルはありません。')}/>
      <Pages operation="GetResourceShareInvitations" member="resourceShareInvitations" base={shareFilter}
        region={region} request={request} revision={revision} columns={invitations} onError={setError}
        label={t('Invitations received by this account','このアカウントが受信した招待')} empty={t('No invitation is addressed to this account.','このアカウント宛ての招待はありません。')}/>
    </SpaceBetween>
  </Container>;
}
