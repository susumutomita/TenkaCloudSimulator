import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {WorkMailUsersView, formatTime, maxQuota, validDisplayName, validEmail, validOrganization, validQuota, validUserName} from './workmail-users.mjs';

export default function WorkMailUsers({region,request,onPending}) {
  const {t} = useLocale();
  const [org,setOrg] = useState('');
  const [name,setName] = useState('');
  const [displayName,setDisplayName] = useState('');
  const [address,setAddress] = useState('');
  const [quota,setQuota] = useState('');
  const [state,setState] = useState(null);
  const view = useRef(null);
  useEffect(()=>{
    const current = new WorkMailUsersView(request,region,next=>{setState(next);onPending(next.changing);});
    view.current = current;
    setState(current.state);
    return ()=>{current.dispose();onPending(false);};
  },[region]);
  const s = state||{};
  const busy = !!s.changing;
  const selected = s.users?.find(user=>user.Id===s.userId);
  return <Container header={<Header variant="h2" description={t('Users and their mailbox metadata. No mail is received, stored or sent, so a mailbox is always 0 MB.','ユーザーとメールボックスのメタデータです。メールの受信・保存・送信は行わないため、メールボックスは常に 0 MB です。')}>{t('WorkMail users','WorkMail ユーザー')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Organization ID','組織 ID')} errorText={org&&!validOrganization(org)?t('Use an m- identifier of 32 hexadecimal characters.','m- と 16 進数 32 文字の ID を指定してください。'):undefined}>
        <Input value={org} disabled={busy} onChange={({detail})=>setOrg(detail.value)}/></FormField>
      <Button disabled={busy||!validOrganization(org)} onClick={()=>view.current?.load(org)}>{t('List users','ユーザーを一覧表示')}</Button>
      {s.usersError&&<Alert type="error" header="ListUsers">{s.usersError}</Alert>}
      {s.users&&<SelectableTable label={t('Users','ユーザー')} rowName={u => (u.Name || '') + ' ' + u.Id}
        variant="embedded" header={<Header counter={'('+s.users.length+')'}>{t('Users','ユーザー')}</Header>} items={s.users}
        selectedItems={selected?[selected]:[]} trackBy="Id" isItemDisabled={()=>busy}
        onSelectionChange={({detail})=>{const next=detail.selectedItems[0];if(next){setAddress('');setQuota('');view.current?.select(next.Id);}}}
        empty={<Box textAlign="center" color="inherit">{t('No users.','ユーザーはいません。')}</Box>}
        columnDefinitions={[{id:'name',header:t('Name','名前'),cell:u=>u.Name||'-',minWidth:120},{id:'state',header:t('State','状態'),cell:u=>u.State||'-',minWidth:100},
          {id:'email',header:t('Email','メールアドレス'),cell:u=>u.Email||'-',minWidth:180},{id:'enabled',header:t('Enabled','有効化日時'),cell:u=>formatTime(u.EnabledDate),minWidth:180}]}/>}
      {s.users&&<SpaceBetween size="s" direction="horizontal">
        <FormField label={t('User name','ユーザー名')}><Input value={name} disabled={busy} onChange={({detail})=>setName(detail.value)}/></FormField>
        <FormField label={t('Display name','表示名')}><Input value={displayName} disabled={busy} onChange={({detail})=>setDisplayName(detail.value)}/></FormField>
        <Button disabled={busy||!validUserName(name)||!validDisplayName(displayName)} onClick={()=>view.current?.createUser(name,displayName).then(()=>{setName('');setDisplayName('');})}>{t('Create user','ユーザーを作成')}</Button>
      </SpaceBetween>}
      {selected&&<Container header={<Header variant="h3">{selected.Name}</Header>}>
        <SpaceBetween size="m">
          {selected.State==='ENABLED'?<>
            {s.mailboxError&&<Alert type="error" header="GetMailboxDetails">{s.mailboxError}</Alert>}
            {s.mailbox&&<KeyValuePairs columns={2} items={[{label:t('Quota (MB)','クォータ (MB)'),value:String(s.mailbox.MailboxQuota)},{label:t('Size (MB)','サイズ (MB)'),value:String(s.mailbox.MailboxSize)}]}/>}
            <SpaceBetween size="s" direction="horizontal">
              <FormField label={t('New quota (MB)','新しいクォータ (MB)')} constraintText={'1-'+maxQuota}><Input value={quota} disabled={busy} inputMode="numeric" onChange={({detail})=>setQuota(detail.value)}/></FormField>
              <Button disabled={busy||!validQuota(quota)} onClick={()=>view.current?.setQuota(quota)}>{t('Set quota','クォータを設定')}</Button>
            </SpaceBetween>
            <Button disabled={busy} onClick={()=>view.current?.disable()}>{t('Disable mailbox','メールボックスを無効化')}</Button>
          </>:<>
            <SpaceBetween size="s" direction="horizontal">
              <FormField label={t('Email address','メールアドレス')} constraintText={t("On the organization's mail domain",'組織のメールドメイン上のアドレス')}><Input value={address} disabled={busy} onChange={({detail})=>setAddress(detail.value)}/></FormField>
              <Button disabled={busy||!validEmail(address)} onClick={()=>view.current?.enable(address)}>{t('Enable mailbox','メールボックスを有効化')}</Button>
            </SpaceBetween>
            <Button disabled={busy} onClick={()=>view.current?.remove()}>{t('Delete user','ユーザーを削除')}</Button>
          </>}
        </SpaceBetween>
      </Container>}
      {s.changeError&&<Alert type="error">{s.changeError}</Alert>}
      {s.changed&&!s.changeError&&<Alert type="success">{s.changed}</Alert>}
    </SpaceBetween>
  </Container>;
}
