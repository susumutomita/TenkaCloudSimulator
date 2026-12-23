import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {AppStreamUsersView} from './appstream-users.mjs';

const emptyUser = {email: '', first: '', last: ''};

// The user pool with each user's stack assignments, fleet-stack associations
// and the streaming session check of a stack and fleet.
export default function AppStreamUsers({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  const [userForm, setUserForm] = useState(emptyUser);
  const [userStack, setUserStack] = useState('');
  const [fleetName, setFleetName] = useState('');
  const [fleetStack, setFleetStack] = useState('');
  useEffect(() => {
    const current = new AppStreamUsersView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.loadUsers();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const selected = state.users?.find(u => u.UserName === state.user);
  const field = (label, value, set, disabled) => <FormField label={label}><Input value={value} disabled={disabled} onChange={e => set(e.detail.value)}/></FormField>;
  return <SpaceBetween size="l">
    <Alert type="info">{t('WorkSpaces Applications in the simulator: fleets stay STOPPED and no streaming session or streaming URL exists. Users are created without the welcome email, because the simulator sends no email.',
      'シミュレーターの WorkSpaces Applications です。フリートは STOPPED のままで、ストリーミングセッションやストリーミング URL は存在しません。シミュレーターはメールを送らないため、ユーザーはウェルカムメールなしで作成されます。')}</Alert>
    {state.writeError && <Alert type="error">{state.writeError}</Alert>}
    {state.written && <Alert type="success">{state.written}</Alert>}
    <Container header={<Header variant="h2" counter={state.users ? '(' + state.users.length + ')' : undefined}
      actions={<Button disabled={state.busy} onClick={() => view.current.loadUsers()}>{t('Refresh', '更新')}</Button>}>{t('User pool', 'ユーザープール')}</Header>}>
      <SpaceBetween size="m">
        {state.usersError && <Alert type="error">{state.usersError}</Alert>}
        <SelectableTable label={t('User pool', 'ユーザープール')} rowName={u => u.UserName}
          items={state.users || []} loading={state.users === null} trackBy="UserName" variant="embedded"
          selectedItems={selected ? [selected] : []} isItemDisabled={() => state.busy}
          onSelectionChange={e => view.current.selectUser(e.detail.selectedItems[0].UserName)} empty={t('No users', 'ユーザーはいません')}
          columnDefinitions={[{id: 'name', header: t('Email', 'メールアドレス'), minWidth: 220, cell: u => u.UserName},
            {id: 'person', header: t('Name', '名前'), minWidth: 140, cell: u => [u.FirstName, u.LastName].filter(Boolean).join(' ') || '-'},
            {id: 'enabled', header: t('Enabled', '有効'), minWidth: 90, cell: u => u.Enabled ? t('Yes', 'はい') : t('No', 'いいえ')},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: u => u.Status ?? '-'}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={state.busy || !state.user} onClick={() => view.current.setUser('EnableUser')}>{t('Enable', '有効にする')}</Button>
          <Button disabled={state.busy || !state.user} onClick={() => view.current.setUser('DisableUser')}>{t('Disable', '無効にする')}</Button>
          <Button disabled={state.busy || !state.user} onClick={() => view.current.setUser('DeleteUser')}>{t('Delete user', 'ユーザーを削除')}</Button>
        </SpaceBetween>
        {field(t('Email address', 'メールアドレス'), userForm.email, v => setUserForm({...userForm, email: v}), state.busy)}
        {field(t('First name (optional)', '名（任意）'), userForm.first, v => setUserForm({...userForm, first: v}), state.busy)}
        {field(t('Last name (optional)', '姓（任意）'), userForm.last, v => setUserForm({...userForm, last: v}), state.busy)}
        <Button variant="primary" disabled={state.busy || !userForm.email} onClick={() => view.current.createUser(userForm).then(() => setUserForm(emptyUser))}>{t('Create user', 'ユーザーを作成')}</Button>
      </SpaceBetween>
    </Container>
    {state.user && <Container header={<Header variant="h2">{t('Stacks of ', 'スタックの割り当て: ')}{state.user}</Header>}>
      <SpaceBetween size="m">
        {state.userStacksError && <Alert type="error">{state.userStacksError}</Alert>}
        <Table items={(state.userStacks || []).map(name => ({name}))} loading={state.userStacks === null} trackBy="name" variant="embedded"
          empty={t('No stacks assigned', '割り当てられたスタックはありません')}
          columnDefinitions={[{id: 'stack', header: t('Stack', 'スタック'), minWidth: 200, cell: r => r.name}]}/>
        {field(t('Stack name', 'スタック名'), userStack, setUserStack, state.busy)}
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={state.busy || !userStack} onClick={() => view.current.assignStack(userStack, true)}>{t('Assign stack', 'スタックを割り当てる')}</Button>
          <Button disabled={state.busy || !userStack} onClick={() => view.current.assignStack(userStack, false)}>{t('Remove assignment', '割り当てを解除')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>}
    <Container header={<Header variant="h2">{t('Fleet and stack associations', 'フリートとスタックの関連付け')}</Header>}>
      <SpaceBetween size="m">
        {field(t('Fleet name', 'フリート名'), fleetName, setFleetName, state.busy)}
        <Button disabled={state.busy || !fleetName} onClick={() => view.current.selectFleet(fleetName)}>{t('Show associated stacks', '関連付けられたスタックを表示')}</Button>
        {state.fleetStacksError && <Alert type="error">{state.fleetStacksError}</Alert>}
        {state.fleet && <>
          <Table items={(state.fleetStacks || []).map(name => ({name}))} loading={state.fleetStacks === null} trackBy="name" variant="embedded"
            header={<Header variant="h3">{state.fleet}</Header>} empty={t('No associated stacks', '関連付けられたスタックはありません')}
            columnDefinitions={[{id: 'stack', header: t('Stack', 'スタック'), minWidth: 200, cell: r => r.name}]}/>
          {field(t('Stack name', 'スタック名'), fleetStack, setFleetStack, state.busy)}
          <SpaceBetween direction="horizontal" size="xs">
            <Button disabled={state.busy || !fleetStack} onClick={() => view.current.associateStack(fleetStack, true)}>{t('Associate', '関連付ける')}</Button>
            <Button disabled={state.busy || !fleetStack} onClick={() => view.current.associateStack(fleetStack, false)}>{t('Disassociate', '関連付けを解除')}</Button>
            <Button disabled={state.busy || !fleetStack} onClick={() => view.current.checkSessions(fleetStack)}>{t('Check sessions', 'セッションを確認')}</Button>
          </SpaceBetween>
          {state.sessionsError && <Alert type="error">{state.sessionsError}</Alert>}
          {state.sessions && <Alert type="info">{state.sessions.items.length === 0 ?
            t('No streaming sessions for ', 'ストリーミングセッションはありません: ') + state.sessions.stack :
            state.sessions.items.length + t(' sessions', ' 件のセッション')}</Alert>}
        </>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
