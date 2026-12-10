import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {loadPrincipals} from './transfer-principals.mjs';

const idle = {rows: [], error: '', loading: true};

// One list of a server with its own rows, error and request. The users list
// and the accesses list never share state, so a failure of one stays visible
// whatever the other does.
function Principals({request, region, server, kind, t}) {
  const [state, setState] = useState(idle);
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    loadPrincipals(request, region, server, kind, controller.signal, setState);
    return () => controller.abort();
  }, [request, region, server.id, kind, revision]);
  const access = kind === 'access';
  const title = access ? t('Accesses', 'アクセス') : t('Users', 'ユーザー');
  const columns = [
    {id: 'name', header: access ? t('Group SID', 'グループ SID') : t('User name', 'ユーザー名'), minWidth: 200, cell: row => <span className="catalog-key">{row.name}</span>, isRowHeader: true},
    {id: 'role', header: t('Role', 'ロール'), minWidth: 280, cell: row => <span className="catalog-key">{row.role}</span>},
    {id: 'type', header: t('Home directory type', 'ホームディレクトリのタイプ'), minWidth: 170, cell: row => row.type},
    {id: 'home', header: t('Home directory', 'ホームディレクトリ'), minWidth: 200, cell: row => <span className="catalog-key">{row.home}</span>},
  ];
  if (!access) columns.push({id: 'keys', header: t('SSH public keys', 'SSH 公開鍵'), minWidth: 140, cell: row => String(row.keys)});
  return <SpaceBetween size="s">
    {state.error && <Alert type="error" header={access ? t('Accesses could not be loaded', 'アクセスを読み込めませんでした') : t('Users could not be loaded', 'ユーザーを読み込めませんでした')}>{state.error}</Alert>}
    <Table items={state.rows} trackBy="key" wrapLines loading={state.loading}
      loadingText={access ? t('Loading accesses', 'アクセスを読み込み中') : t('Loading users', 'ユーザーを読み込み中')}
      ariaLabels={{tableLabel: access ? t('Directory group accesses', 'ディレクトリグループのアクセス') : t('Service-managed users', 'サービスマネージドユーザー')}}
      empty={<Box textAlign="center" color="inherit">{access ? t('This server has no accesses.', 'このサーバーにアクセスはありません。') : t('This server has no users.', 'このサーバーにユーザーはありません。')}</Box>}
      header={<Header variant="h2" counter={state.loading || state.error ? undefined : '(' + state.rows.length + ')'}
        description={access
          ? t('Stored configuration only. No directory is contacted and no group member can log in.', '保存された設定のみです。ディレクトリには接続せず、グループのメンバーはログインできません。')
          : t('Stored configuration only. The server has no endpoint, so no user can log in and no key is used.', '保存された設定のみです。サーバーにエンドポイントがないため、ユーザーはログインできず、鍵も使われません。')}
        actions={<Button iconName="refresh" disabled={state.loading} ariaLabel={access ? t('Refresh accesses', 'アクセスを更新') : t('Refresh users', 'ユーザーを更新')}
          onClick={() => setRevision(value => value + 1)}/>}>{title}</Header>}
      columnDefinitions={columns}/>
  </SpaceBetween>;
}

// Users and accesses of one stored AWS Transfer Family server, read with
// ListUsers and ListAccesses. Both lists are read-only here.
export default function TransferPrincipals({request, region, server, t}) {
  return <SpaceBetween size="l">
    <Principals request={request} region={region} server={server} kind="user" t={t}/>
    <Principals request={request} region={region} server={server} kind="access" t={t}/>
  </SpaceBetween>;
}
