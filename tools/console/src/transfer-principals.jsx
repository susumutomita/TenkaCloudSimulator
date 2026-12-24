import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import CopyToClipboard from '@cloudscape-design/components/copy-to-clipboard';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {openPorts} from './local-ports.mjs';
import {loadPrincipals, sftpCommand} from './transfer-principals.mjs';

const idle = {rows: [], error: '', loading: true};

// One list of a server with its own rows, error and request. The users list
// and the accesses list never share state, so a failure of one stays visible
// whatever the other does.
function Principals({request, region, server, kind, t}) {
  const [state, setState] = useState(idle);
  const [ports, setPorts] = useState([]);
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    loadPrincipals(request, region, server, kind, controller.signal, setState);
    if (kind === 'user') openPorts(request, controller.signal).then(setPorts, () => {}); // without them no command is shown
    return () => controller.abort();
  }, [request, region, server.id, kind, revision]);
  const access = kind === 'access';
  const title = access ? t('Accesses', 'アクセス') : t('Users', 'ユーザー');
  const columns = [
    {id: 'name', header: access ? t('Group SID', 'グループ SID') : t('User name', 'ユーザー名'), minWidth: 150, cell: row => <span className="catalog-key">{row.name}</span>, isRowHeader: true},
    {id: 'role', header: t('Role', 'ロール'), minWidth: 210, cell: row => <span className="catalog-key">{row.role}</span>},
    {id: 'type', header: t('Home directory type', 'ホームディレクトリのタイプ'), minWidth: 130, cell: row => row.type},
    {id: 'home', header: t('Home directory', 'ホームディレクトリ'), minWidth: 160, cell: row => <span className="catalog-key">{row.home}</span>},
  ];
  if (!access) columns.push({id: 'keys', header: t('SSH public keys', 'SSH 公開鍵'), minWidth: 110, cell: row => String(row.keys)}, {id: 'connect', header: t('Connect', '接続'), minWidth: 220, cell: row => {
    const command = sftpCommand(row.name, server, ports);
    return command ? <CopyToClipboard copyButtonText={t('Copy SFTP command', 'SFTP コマンドをコピー')} textToCopy={command}
      copySuccessText={t('Copied', 'コピーしました')} copyErrorText={t('Could not copy', 'コピーできませんでした')}/> : '-';
  }});
  return <SpaceBetween size="s">
    {state.error && <Alert type="error" header={access ? t('Accesses could not be loaded', 'アクセスを読み込めませんでした') : t('Users could not be loaded', 'ユーザーを読み込めませんでした')}>{state.error}</Alert>}
    <Table items={state.rows} trackBy="key" wrapLines loading={state.loading}
      loadingText={access ? t('Loading accesses', 'アクセスを読み込み中') : t('Loading users', 'ユーザーを読み込み中')}
      ariaLabels={{tableLabel: access ? t('Directory group accesses', 'ディレクトリグループのアクセス') : t('Service-managed users', 'サービスマネージドユーザー')}}
      empty={<Box textAlign="center" color="inherit">{access ? t('This server has no accesses.', 'このサーバーにアクセスはありません。') : t('This server has no users.', 'このサーバーにユーザーはありません。')}</Box>}
      header={<Header variant="h2" counter={state.loading || state.error ? undefined : '(' + state.rows.length + ')'}
        description={access
          ? t('Stored configuration only. No directory is contacted and no group member can log in.', '保存された設定のみです。ディレクトリには接続せず、グループのメンバーはログインできません。')
          : t('While the server is ONLINE, SFTP clients on this computer sign in with the private key of an SSH public key of the user.', 'サーバーが ONLINE の間、このコンピューターの SFTP クライアントは、ユーザーの SSH 公開鍵に対応する秘密鍵でサインインできます。')}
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
