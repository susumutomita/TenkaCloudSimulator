import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {buildTime, codeBuildCall, deleteBuild, listBuilds, listProjects, phaseSummary, sectionLoader, writeTarget} from './codebuild-builds.mjs';

const idle = {key: null, loading: false, items: null, error: null};

// Builds of one project: list, start, stop and delete. The project list, the
// build list and the write buttons each keep their own state and error.
export default function CodeBuildBuilds({region, request, t, onSaving}) {
  const [projects, setProjects] = useState(idle);
  const [builds, setBuilds] = useState(idle);
  const [project, setProject] = useState('');
  const [buildId, setBuildId] = useState('');
  const [action, setAction] = useState({busy: false, error: null, done: null});
  const current = useRef('');
  const writing = useRef(null);
  const projectLoader = useMemo(() => sectionLoader(setProjects), []);
  const buildLoader = useMemo(() => sectionLoader(setBuilds), []);
  const loadProjects = useCallback(() => projectLoader.load(region, signal => listProjects(request, region, signal)), [projectLoader, request, region]);
  const loadBuilds = useCallback(name => buildLoader.load(name, signal => listBuilds(request, region, name, signal)), [buildLoader, request, region]);
  useEffect(() => {
    loadProjects();
    return () => {projectLoader.clear(); buildLoader.clear(); writing.current?.abort();};
  }, [loadProjects, projectLoader, buildLoader]);
  const choose = name => {
    // A new selection drops the detail and the pending load of the old one.
    current.current = name; setProject(name); setBuildId(''); setAction({busy: false, error: null, done: null});
    writing.current?.abort(); writing.current = null;
    loadBuilds(name);
  };
  const write = async (work, done) => {
    if (writing.current) return;
    const controller = new AbortController();
    const name = project;
    writing.current = controller; setAction({busy: true, error: null, done: null}); onSaving(true);
    try {
      await work(controller.signal);
      if (writing.current !== controller) return;
      setAction({busy: false, error: null, done});
    } catch (error) {
      if (writing.current !== controller) return;
      setAction({busy: false, error: error.message, done: null});
    } finally {
      onSaving(false);
    }
    writing.current = null;
    if (current.current === name) {setBuildId(''); loadBuilds(name);}
  };
  const target = writeTarget(builds, project, buildId);
  const names = projects.items || [];
  return <Container header={<Header variant="h2" counter={builds.key === project && builds.items ? '(' + builds.items.length + ')' : undefined}
    description={t('By default, NO_SOURCE builds interpret true, false and sleep in an inline buildspec. Enable service routing for CodeBuild to read a ZIP from S3. Running Node.js 24 requires a separately configured offline worker.',
      '既定の NO_SOURCE ビルドでは、インラインの buildspec に書いた true、false、sleep を実行します。CodeBuild のサービスルーティングを有効にすると、S3 の ZIP を読み込めます。Node.js 24 の実行には、オフラインワーカーの設定も必要です。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={projects.loading} onClick={() => loadProjects()}>{t('Refresh projects', 'プロジェクトを再読み込み')}</Button>
      <Button disabled={!project || builds.loading} onClick={() => loadBuilds(project)}>{t('Refresh builds', 'ビルドを再読み込み')}</Button>
    </SpaceBetween>}>{t('Builds', 'ビルド')}</Header>}>
    <SpaceBetween size="m">
      {projects.error && <Alert type="error" header={t('Projects could not be listed', 'プロジェクトを一覧できませんでした')}>{projects.error}</Alert>}
      <FormField label={t('Build project', 'ビルドプロジェクト')}>
        <Select selectedOption={project ? {value: project, label: project} : null} disabled={projects.loading || action.busy || !names.length}
          placeholder={projects.loading ? t('Loading projects', 'プロジェクトを読み込み中') : names.length ? t('Choose a project', 'プロジェクトを選択') : t('No projects', 'プロジェクトはありません')}
          options={names.map(value => ({value, label: value}))} onChange={e => choose(e.detail.selectedOption.value)}/>
      </FormField>
      {builds.error && <Alert type="error" header={t('Builds could not be listed', 'ビルドを一覧できませんでした')}>{builds.error}</Alert>}
      {action.error && <Alert type="error" header={t('The request failed', 'リクエストは失敗しました')}>{action.error}</Alert>}
      {action.done && <Alert type="success">{action.done}</Alert>}
      {project && <SelectableTable label={t('Builds', 'ビルド')} rowName={item => '#' + item.buildNumber}
        items={builds.key === project && builds.items ? builds.items : []} loading={builds.loading} loadingText={t('Loading builds', 'ビルドを読み込み中')}
        trackBy="id" variant="embedded" wrapLines selectedItems={target ? [target] : []}
        onSelectionChange={e => setBuildId(e.detail.selectedItems[0]?.id || '')} empty={t('No builds', 'ビルドはありません')}
        columnDefinitions={[{id: 'number', header: t('Build', 'ビルド'), minWidth: 90, cell: item => '#' + item.buildNumber},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: item => item.buildStatus},
          {id: 'phase', header: t('Current phase', '現在のフェーズ'), minWidth: 140, cell: item => item.currentPhase},
          {id: 'start', header: t('Started', '開始'), minWidth: 220, cell: item => buildTime(item.startTime)},
          {id: 'end', header: t('Ended', '終了'), minWidth: 220, cell: item => buildTime(item.endTime)},
          {id: 'phases', header: t('Phases', 'フェーズ'), minWidth: 320, cell: item => phaseSummary(item)}]}/>}
      {project && <SpaceBetween direction="horizontal" size="xs">
        <Button variant="primary" disabled={action.busy} onClick={() => write(signal => codeBuildCall(request, region, 'StartBuild', {projectName: project}, signal), t('Build started', 'ビルドを開始しました'))}>{t('Start build', 'ビルドを開始')}</Button>
        <Button disabled={action.busy || !target || target.buildComplete} onClick={() => write(signal => codeBuildCall(request, region, 'StopBuild', {id: target.id}, signal), t('Build stopped', 'ビルドを停止しました'))}>{t('Stop build', 'ビルドを停止')}</Button>
        <Button disabled={action.busy || !target || !target.buildComplete} onClick={() => write(signal => deleteBuild(request, region, target.id, signal), t('Build deleted', 'ビルドを削除しました'))}>{t('Delete build', 'ビルドを削除')}</Button>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
