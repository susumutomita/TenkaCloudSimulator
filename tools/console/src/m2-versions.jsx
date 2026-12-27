import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import M2Batch from './m2-batch.jsx';
import {Controller, initialState, isoTime, prettyDefinition} from './m2-versions.mjs';

// M2ApplicationVersions lists the stored versions of an AWS Mainframe
// Modernization application and shows each version's definition.
export default function M2ApplicationVersions({region, request, busy, write}) {
  const {t} = useLocale();
  const [state, setState] = useState(initialState);
  const controller = useRef(null);
  if (!controller.current) controller.current = new Controller(request, region, setState);
  const c = controller.current;
  useEffect(() => {
    c.loadApps();
    return () => c.dispose();
  }, []);
  const selected = state.apps.items.find(a => a.applicationId === state.appId);
  const detail = state.detail.value;
  return <Container header={<Header variant="h2" description={t('Each version keeps the definition it was created with', '各バージョンは作成時の定義を保持します')}>
    {t('Application versions', 'アプリケーションバージョン')}</Header>}>
    <SpaceBetween size="l">
      <SpaceBetween size="s">
        <FormField label={t('Application', 'アプリケーション')} errorText={state.apps.error}>
          <Select disabled={busy} statusType={state.apps.loading ? 'loading' : 'finished'} placeholder={t('Choose an application', 'アプリケーションを選択')}
            selectedOption={selected ? {value: selected.applicationId, label: selected.name} : null}
            options={state.apps.items.map(a => ({value: a.applicationId, label: a.name, description: a.applicationId}))}
            onChange={({detail}) => c.selectApp(detail.selectedOption.value)}/>
        </FormField>
        <Button disabled={busy} onClick={() => c.loadApps()}>{t('Refresh applications', 'アプリケーションを再読み込み')}</Button>
      </SpaceBetween>
      {state.appId && <SelectableTable label={t('Versions', 'バージョン')} rowName={v => String(v.applicationVersion)}
        header={<Header variant="h3" counter={'(' + state.versions.items.length + ')'}>{t('Versions', 'バージョン')}</Header>}
        loading={state.versions.loading} loadingText={t('Loading versions', 'バージョンを読み込み中')} items={state.versions.items} trackBy="applicationVersion"
        selectedItems={state.versions.items.filter(v => v.applicationVersion === state.version)}
        onSelectionChange={({detail}) => c.selectVersion(detail.selectedItems[0]?.applicationVersion || 0)}
        empty={<Box textAlign="center">{state.versions.error ? '' : t('No stored versions', '保存されたバージョンはありません')}</Box>}
        columnDefinitions={[
          {id: 'version', header: t('Version', 'バージョン'), cell: v => v.applicationVersion, minWidth: 90},
          {id: 'status', header: t('Status', 'ステータス'), cell: v => v.status, minWidth: 110},
          {id: 'created', header: t('Created', '作成日時'), cell: v => isoTime(v.creationTime), minWidth: 200},
        ]}
        footer={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={state.versions.loading || state.versions.page === 0} onClick={() => c.loadVersions(state.versions.page - 1)}>{t('Previous', '前へ')}</Button>
          <Box padding={{top: 'xxs'}}>{t('Page ', 'ページ ') + (state.versions.page + 1)}</Box>
          <Button disabled={state.versions.loading || !state.versions.hasNext} onClick={() => c.loadVersions(state.versions.page + 1)}>{t('Next', '次へ')}</Button>
        </SpaceBetween>}/>}
      {state.versions.error && <Alert type="error" header={t('Versions could not be listed', 'バージョンを一覧できませんでした')}>{state.versions.error}</Alert>}
      {state.detail.error && <Alert type="error" header={t('The version could not be read', 'バージョンを読み取れませんでした')}>{state.detail.error}</Alert>}
      {state.detail.loading && <Box>{t('Loading the definition', '定義を読み込み中')}</Box>}
      {detail && <SpaceBetween size="s">
        <KeyValuePairs columns={3} items={[
          {label: t('Version', 'バージョン'), value: String(detail.applicationVersion)},
          {label: t('Created', '作成日時'), value: isoTime(detail.creationTime)},
          {label: t('Description', '説明'), value: detail.description || '-'},
        ]}/>
        <FormField label={t('Definition', '定義')}>
          <Box variant="code"><pre style={{margin: 0, whiteSpace: 'pre-wrap', overflowWrap: 'anywhere'}}>{prettyDefinition(detail.definitionContent)}</pre></Box>
        </FormField>
      </SpaceBetween>}
      {selected && (selected.engineType === 'microfocus'
        ? <M2Batch key={state.appId} request={request} region={region} applicationId={state.appId} busy={busy} write={write}
            version={state.versions.items.find(item => item.applicationVersion === state.version)?.applicationVersion}/>
        : <Alert type="info">{t('Only Micro Focus applications support batch jobs here.', 'ここでバッチジョブを実行できるのは Micro Focus アプリケーションのみです。')}</Alert>)}
    </SpaceBetween>
  </Container>;
}
