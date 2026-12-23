import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {listPackages, listVersions} from './codeartifact-packages.mjs';

// Generic packages of one repository from ListPackages, and the versions of
// the selected package from ListPackageVersions. Every page is followed.
export default function CodeArtifactPackages({request, region, repository, t}) {
  const [packages, setPackages] = useState([]);
  const [versions, setVersions] = useState(null);
  const [selected, setSelected] = useState(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  // The view builds the repository anew on each render; its ARN names it.
  const {arn} = repository;
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError(''); setVersions(null);
    listPackages(request, region, repository, controller.signal)
      .then(rows => {if (!controller.signal.aborted) setPackages(rows);})
      .catch(e => {if (!controller.signal.aborted) {setPackages([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, arn, revision]);
  useEffect(() => {
    if (!selected) return undefined;
    const controller = new AbortController();
    setVersions(null); setError('');
    listVersions(request, region, repository, selected, controller.signal)
      .then(rows => {if (!controller.signal.aborted) setVersions(rows);})
      .catch(e => {if (!controller.signal.aborted) {setVersions([]); setError(e.message);}});
    return () => controller.abort();
  }, [request, region, arn, selected, revision]);
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    <Table items={packages} trackBy="key" wrapLines loading={loading} loadingText={t('Loading packages', 'パッケージを読み込み中')}
      ariaLabels={{tableLabel: t('Generic packages', 'generic パッケージ')}}
      empty={<Box textAlign="center" color="inherit">{t('This repository has no packages.', 'このリポジトリにパッケージはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + packages.length + ')'}
        description={t('From ListPackages. Only generic packages published to the simulator exist; nothing is fetched from a public registry.',
          'ListPackages の結果です。シミュレーターに公開した generic パッケージだけが存在し、公開レジストリからは取得しません。')}
        actions={<Button iconName="refresh" disabled={loading} ariaLabel={t('Refresh packages', 'パッケージを更新')}
          onClick={() => setRevision(value => value + 1)}/>}>{t('Packages', 'パッケージ')}</Header>}
      columnDefinitions={[
        {id: 'name', header: t('Package', 'パッケージ'), minWidth: 200, cell: p => <span className="catalog-key">{p.name}</span>, isRowHeader: true},
        {id: 'namespace', header: t('Namespace', '名前空間'), minWidth: 160, cell: p => p.namespace},
        {id: 'versions', header: t('Versions', 'バージョン'), minWidth: 160, cell: p => <Button ariaLabel={t('Show versions of ', '次のバージョンを表示: ') + p.name}
          onClick={() => setSelected(p)}>{t('Show versions', 'バージョンを表示')}</Button>},
      ]}/>
    {selected && <Table items={versions || []} trackBy="version" variant="container" wrapLines loading={versions === null}
      loadingText={t('Loading versions', 'バージョンを読み込み中')}
      ariaLabels={{tableLabel: t('Package versions', 'パッケージのバージョン')}}
      empty={<Box textAlign="center" color="inherit">{t('This package has no versions.', 'このパッケージにバージョンはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + (versions || []).length + ')'}
        description={<>{t('Versions of ', '次のバージョン: ')}<span className="catalog-key">{selected.namespace + '/' + selected.name}</span>{t(', newest first.', '（新しい順）')}</>}>
        {t('Versions', 'バージョン')}</Header>}
      columnDefinitions={[
        {id: 'version', header: t('Version', 'バージョン'), minWidth: 140, cell: v => <span className="catalog-key">{v.version}</span>, isRowHeader: true},
        {id: 'status', header: t('Status', 'ステータス'), minWidth: 140, cell: v => v.status},
        {id: 'revision', header: t('Revision', 'リビジョン'), minWidth: 260, cell: v => <span className="catalog-key">{v.revision}</span>},
      ]}/>}
  </SpaceBetween>;
}
