import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {loadPage, ramCall, validPrincipal, validResource, when} from './ram-sharing.mjs';

function Pages({operation, base, region, request, revision, columns, empty, label}) {
  const {t} = useLocale();
  const [index,setIndex] = useState(0);
  const [tokens,setTokens] = useState([undefined]);
  const [rows,setRows] = useState([]);
  const [loading,setLoading] = useState(true);
  const [error,setError] = useState('');
  useEffect(()=>{setIndex(0);setTokens([undefined]);},[revision,base.resourceShareArns?.[0]]);
  useEffect(()=>{
    const controller = new AbortController();
    setLoading(true);
    loadPage(request,region,operation,base,tokens,index,controller.signal).then(result=>{
      if(!result) return;
      setRows(result.rows);setTokens(current=>result.error?current:result.tokens);setError(result.error);setLoading(false);
    });
    return ()=>controller.abort();
  },[index,revision,region,base.resourceShareArns?.[0]]);
  return <SpaceBetween size="s">{error&&<Alert type="error">{error}</Alert>}<Table wrapLines loading={loading} loadingText={t('Loading','読み込み中')} items={rows} columnDefinitions={columns}
    empty={empty} header={<Header counter={'('+rows.length+')'}>{label}</Header>}
    pagination={<Pagination currentPageIndex={index+1} pagesCount={Math.max(tokens.length,index+1)}
      openEnd={tokens.length>index+1} onChange={({detail})=>setIndex(detail.currentPageIndex-1)}
      onNextPageClick={({detail})=>{if(tokens[detail.requestedPageIndex-1])setIndex(detail.requestedPageIndex-1);}}/>}/></SpaceBetween>;
}

export default function RamSharing({request, region, arn}) {
  const {t} = useLocale();
  const [entered,setEntered] = useState({principals:'',resourceArns:''});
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
  // Both sides of a share are associations: they differ in the member of the
  // request, the rule for a value and the texts.
  const sides = [
    {type:'PRINCIPAL',member:'principals',valid:validPrincipal,field:t('Account ID','アカウント ID'),constraint:t('12 digits','12 桁の数字'),
      add:t('Add principal','プリンシパルを追加'),added:t('Principal added','プリンシパルを追加しました'),removed:t('Principal removed','プリンシパルを削除しました'),
      label:t('Principals','プリンシパル'),entity:t('Principal','プリンシパル'),empty:t('No principal is associated.','関連付けられたプリンシパルはありません。')},
    {type:'RESOURCE',member:'resourceArns',valid:validResource,field:t('Resource ARN','リソース ARN'),
      constraint:t('A transit gateway, or a VPC Lattice service or service network, of this Region','このリージョンの Transit Gateway、VPC Lattice のサービスまたはサービスネットワーク'),
      add:t('Add resource','リソースを追加'),added:t('Resource added','リソースを追加しました'),removed:t('Resource removed','リソースを削除しました'),
      label:t('Resources','リソース'),entity:t('Resource','リソース'),empty:t('No resource is associated.','関連付けられたリソースはありません。')},
  ];
  const columns = side => [
    {id:'entity',header:side.entity,minWidth:180,cell:item=>item.associatedEntity},
    {id:'status',header:t('Status','ステータス'),minWidth:180,cell:item=>item.statusMessage?<div>{item.status}<Box color="text-body-secondary" fontSize="body-s">{item.statusMessage}</Box></div>:item.status},
    {id:'created',header:t('Associated','関連付け日時'),minWidth:200,cell:item=>when(item.creationTime)},
    {id:'remove',header:t('Actions','操作'),minWidth:150,cell:item=><Button wrapText={false} disabled={busy} onClick={()=>act('DisassociateResourceShare',{resourceShareArn:arn,[side.member]:[item.associatedEntity]},side.removed)}>{t('Remove','削除')}</Button>},
  ];
  const invitations = [
    {id:'receiver',header:t('Receiver account','受信アカウント'),minWidth:150,cell:item=>item.receiverAccountId},
    {id:'status',header:t('Status','ステータス'),minWidth:130,cell:item=>item.status},
    {id:'sent',header:t('Updated','更新日時'),minWidth:200,cell:item=>when(item.invitationTimestamp)},
    {id:'answer',header:t('Actions','操作'),minWidth:220,cell:item=>item.status==='PENDING'?<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy} onClick={()=>act('AcceptResourceShareInvitation',{resourceShareInvitationArn:item.resourceShareInvitationArn},t('Invitation accepted','招待を承諾しました'))}>{t('Accept','承諾')}</Button>
      <Button disabled={busy} onClick={()=>act('RejectResourceShareInvitation',{resourceShareInvitationArn:item.resourceShareInvitationArn},t('Invitation rejected','招待を拒否しました'))}>{t('Reject','拒否')}</Button></SpaceBetween>:''},
  ];
  return <Container header={<Header variant="h2" description={t('Principals are 12-digit account IDs. The simulator account can answer only the invitations addressed to itself, and no other account can use a shared resource.','プリンシパルは 12 桁のアカウント ID です。シミュレーターのアカウントは自身宛ての招待にのみ応答でき、他のアカウントが共有リソースを使うことはできません。')}>{t('Principals, resources and invitations','プリンシパル、リソース、招待')}</Header>}>
    <SpaceBetween size="m">
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
      {sides.map(side=><SpaceBetween key={side.type} size="m">
        <FormField label={side.field} constraintText={side.constraint}>
          <SpaceBetween direction="horizontal" size="xs">
            <Input value={entered[side.member]} disabled={busy} onChange={({detail})=>setEntered(current=>({...current,[side.member]:detail.value}))}/>
            <Button variant="primary" disabled={busy||!side.valid(entered[side.member])}
              onClick={()=>act('AssociateResourceShare',{resourceShareArn:arn,[side.member]:[entered[side.member]]},side.added)}>{side.add}</Button>
          </SpaceBetween>
        </FormField>
        <Pages operation="GetResourceShareAssociations" base={{...shareFilter,associationType:side.type}}
          region={region} request={request} revision={revision} columns={columns(side)} label={side.label} empty={side.empty}/>
      </SpaceBetween>)}
      <Pages operation="GetResourceShareInvitations" base={shareFilter}
        region={region} request={request} revision={revision} columns={invitations}
        label={t('Invitations received by this account','このアカウントが受信した招待')} empty={t('No invitation is addressed to this account.','このアカウント宛ての招待はありません。')}/>
    </SpaceBetween>
  </Container>;
}
