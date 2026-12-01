import React, {useCallback,useLayoutEffect,useMemo,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {amplifyAppsClient} from './amplify-apps.mjs';

const begin = active => {
  active.current?.abort();
  const read = new AbortController();
  active.current = read;
  return read;
};
const current = (active,read) => active.current === read && !read.signal.aborted;
// Preserve the saved name verbatim, but keep every detail control discoverable.
const hasVisibleName = name => /[^\p{White_Space}\p{Default_Ignorable_Code_Point}\p{Cc}]/u.test(name);

export default function AmplifyApps({request,capabilities,authenticationRequired,region,principal,origin,scopeKey}) {
  const {t} = useLocale(), active = useRef(null);
  const client = useMemo(() => amplifyAppsClient({request,capabilities,authenticationRequired,region,principal,origin}),
    [request,capabilities,authenticationRequired,region,principal,origin,scopeKey]);
  const [view,setView] = useState(null);
  const load = useCallback(async () => {
    if (!client) return;
    const read = begin(active);
    setView({client,busy:true});
    try {
      const rows = await client.list(read.signal);
      if (current(active,read)) setView({client,rows});
    } catch (error) {
      if (current(active,read)) setView({client,listError:error.kind || 'unavailable'});
    }
  },[client]);
  useLayoutEffect(() => {
    void load();
    return () => { active.current?.abort(); active.current = null; };
  },[load]);
  const state = view?.client === client ? view : null;

  async function open(row) {
    if (!client || !state?.rows?.includes(row)) return;
    const rows = state.rows, read = begin(active);
    setView({client,rows,detailBusy:true});
    try {
      const detail = await client.detail(row,read.signal);
      if (current(active,read)) setView({client,rows,detail});
    } catch (error) {
      if (current(active,read)) setView({client,rows,detailError:error.kind || 'unavailable'});
    }
  }
  function message(kind) {
    if (kind === 'denied') return t('This identity cannot read the requested Amplify applications.', 'この ID には指定された Amplify アプリを読み取る権限がありません。');
    if (kind === 'missing' || kind === 'stale') return t('This application is no longer the selected record. Refresh to see the current list.',
      '選択したアプリを確認できません。更新して現在の一覧を表示してください。');
    return t('Could not confirm the saved Amplify apps. Refresh to try again.', '保存済みの Amplify アプリを確認できませんでした。更新して再試行してください。');
  }
  const detail = state?.detail;
  const header = <Header variant="h1" description={t('Saved regional app metadata only. Builds, hosting and deployments are not run here.',
    '保存済みのリージョン別アプリ情報のみ表示します。ビルド、ホスティング、デプロイは実行しません。')}>AWS Amplify</Header>;
  return <ContentLayout header={header}>{client ? <>
    <Table trackBy="id" items={state?.rows || []}
      loading={!state || state.busy === true} loadingText={t('Loading applications','アプリを読み込み中')}
      ariaLabels={{tableLabel:t('Amplify applications','Amplify アプリ')}}
      header={<Header variant="h2" actions={<Button onClick={load} disabled={!state || state.busy === true}>{t('Refresh','更新')}</Button>}>
        {t('Applications','アプリ')}</Header>}
      empty={state?.listError ? <Alert type="error">{message(state.listError)}</Alert>
        : <Box>{t('No saved applications in this Region.','このリージョンに保存されたアプリはありません。')}</Box>}
      columnDefinitions={[
        {id:'name',header:t('Name','名前'),cell:item=><Button variant="inline-link" onClick={()=>open(item)}>
          {hasVisibleName(item.name)?item.name:t('Open app '+item.id,'アプリ '+item.id+' を開く')}</Button>},
        {id:'id',header:t('App ID','アプリ ID'),cell:item=><code>{item.id}</code>},
        {id:'platform',header:t('Platform','プラットフォーム'),cell:item=>item.platform},
      ]}/>
    {state?.detailBusy && <p role="status">{t('Loading application details','アプリの詳細を読み込み中')}</p>}
    {state?.detailError && <Alert type="error">{message(state.detailError)}</Alert>}
    {detail && <Container header={<Header variant="h2">{t('Application details','アプリの詳細')}</Header>}>
      <KeyValuePairs columns={2} items={[
        {label:t('Name','名前'),value:hasVisibleName(detail.name)?detail.name:'—'},
        {label:t('App ID','アプリ ID'),value:<code>{detail.id}</code>},
        {label:'ARN',value:<code>{detail.arn}</code>},
        {label:t('Platform','プラットフォーム'),value:detail.platform},
        {label:t('Branch auto-build configured','ブランチの自動ビルド設定'),
          value:detail.branchAutoBuild?t('Enabled','有効'):t('Disabled','無効')},
        {label:t('Updated (UTC)','更新日時（UTC）'),value:new Date(detail.updatedAt*1000).toISOString()},
      ]}/>
    </Container>}
  </> : <Alert type="info">{t('This local session does not offer the Amplify app view.', 'このローカルセッションでは Amplify アプリを表示できません。')}</Alert>}</ContentLayout>;
}
