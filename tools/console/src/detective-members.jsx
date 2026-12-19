import React, {useEffect, useRef, useState} from 'react';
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
import {createMembersStore, initialState, validAccountId, validEmail} from './detective-members.mjs';

export default function DetectiveMembers({region,request,onPending}) {
  const {t} = useLocale();
  const [state,setState] = useState(initialState);
  const [account,setAccount] = useState('');
  const [email,setEmail] = useState('');
  const store = useRef(null);
  useEffect(()=>{
    const created = createMembersStore({request,region,notify:setState});
    store.current=created;
    created.loadGraphs();
    return ()=>{created.dispose();store.current=null;onPending(false);};
  },[]);
  useEffect(()=>{onPending(state.write.busy);},[state.write.busy]);
  const {graphs,graphArn,members,write} = state;
  const busy = write.busy;
  const notice = write.notice && ({
    enabled: {type:'success',text:t('Detective is enabled in this Region.','このリージョンで Detective を有効にしました。')},
    invited: {type:'success',text:t('The account matches the local Organizations ledger and is INVITED.','アカウントはローカルの Organizations 台帳と一致し、INVITED になりました。')},
    unverified: {type:'warning',text:t('The account and email address match no account of the local Organizations ledger: VERIFICATION_FAILED.','アカウントとメールアドレスがローカルの Organizations 台帳のどのアカウントとも一致しません: VERIFICATION_FAILED。')},
    removed: {type:'success',text:t('The member was removed.','メンバーを削除しました。')},
    unprocessed: {type:'warning',text:t('The account was not processed: ','アカウントは処理されませんでした: ')+write.notice.reason},
  })[write.notice.kind];
  return <Container header={<Header variant="h2" description={t('Invitations are verified against the local AWS Organizations account ledger. No email is sent and no data is ingested.','招待はローカルの AWS Organizations アカウント台帳と照合されます。メールは送信されず、データも取り込まれません。')}>{t('Behavior graph members','動作グラフのメンバー')}</Header>}>
    <SpaceBetween size="m">
      {graphs.error&&<Alert type="error" header={t('The behavior graph could not be listed','動作グラフを一覧できませんでした')}>{graphs.error}</Alert>}
      {graphArn ? <Box>{t('Behavior graph','動作グラフ')}: <code>{graphArn}</code></Box>
        : graphs.status==='ready' && <SpaceBetween size="s">
            <Box>{t('Detective is not enabled in this Region.','このリージョンでは Detective が有効ではありません。')}</Box>
            <Button variant="primary" disabled={busy} onClick={()=>store.current?.enable()}>{t('Enable Detective','Detective を有効にする')}</Button>
          </SpaceBetween>}
      {write.error&&<Alert type="error" header={t('The change was refused','変更は拒否されました')}>{write.error}</Alert>}
      {notice&&<Alert type={notice.type}>{notice.text}</Alert>}
      {members.error&&<Alert type="error" header={t('The members could not be listed','メンバーを一覧できませんでした')}>{members.error}</Alert>}
      {graphArn&&<Table variant="embedded" loading={members.status==='loading'} loadingText={t('Loading members','メンバーを読み込み中')} items={members.items} trackBy="AccountId"
        header={<Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={members.page===0||members.status==='loading'} onClick={()=>store.current?.previous()}>{t('Previous','前へ')}</Button>
          <Box padding={{top:'xxs'}}>{t('Page','ページ')} {members.page+1}</Box>
          <Button disabled={!members.hasNext||members.status==='loading'} onClick={()=>store.current?.next()}>{t('Next','次へ')}</Button>
          <Button iconName="refresh" ariaLabel={t('Refresh members','メンバーを再読み込み')} onClick={()=>store.current?.refresh()}/>
        </SpaceBetween>}>{t('Members','メンバー')}</Header>}
        empty={members.status==='ready'?t('No members on this page','このページにメンバーはいません'):''}
        columnDefinitions={[
          {id:'account',header:t('Account ID','アカウント ID'),cell:item=>item.AccountId,minWidth:150},
          {id:'email',header:t('Email address','メールアドレス'),cell:item=>item.EmailAddress,minWidth:190},
          {id:'status',header:t('Status','ステータス'),cell:item=>item.Status,minWidth:180},
          {id:'invited',header:t('Invited','招待日時'),cell:item=>item.InvitedTime||'-',minWidth:190},
          {id:'updated',header:t('Updated','更新日時'),cell:item=>item.UpdatedTime,minWidth:190},
          {id:'remove',header:t('Actions','操作'),minWidth:110,cell:item=><Button variant="inline-link" disabled={busy} ariaLabel={t('Remove member ','メンバーを削除 ')+item.AccountId} onClick={()=>store.current?.remove(item.AccountId)}>{t('Remove','削除')}</Button>},
        ]}/>}
      {graphArn&&<SpaceBetween size="s">
        <FormField label={t('Account ID','アカウント ID')} errorText={account&&!validAccountId(account)?t('Use 12 digits.','12 桁の数字を指定してください。'):undefined}>
          <Input value={account} disabled={busy} onChange={({detail})=>setAccount(detail.value)}/></FormField>
        <FormField label={t('Root user email address','ルートユーザーのメールアドレス')} errorText={email&&!validEmail(email)?t('Use an email address with a domain name, at most 64 characters.','ドメイン名を含む 64 文字以内のメールアドレスを指定してください。'):undefined}>
          <Input value={email} disabled={busy} onChange={({detail})=>setEmail(detail.value)}/></FormField>
        <Button variant="primary" disabled={busy||!validAccountId(account)||!validEmail(email)} onClick={()=>store.current?.invite(account,email)}>{t('Invite account','アカウントを招待')}</Button>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
