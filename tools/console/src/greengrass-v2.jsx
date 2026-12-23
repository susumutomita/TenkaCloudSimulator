import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {componentPath, deploymentBody, deploymentPath, fetchPage, nextPage, recipeBody, send, versionLoader} from './greengrass-v2.mjs';

const sampleRecipe = JSON.stringify({RecipeFormatVersion: '2020-01-25', ComponentName: 'com.example.HelloWorld', ComponentVersion: '1.0.0',
  ComponentPublisher: 'Example', Manifests: [{Platform: {os: 'linux'}, Lifecycle: {run: 'echo Hello'}}]}, null, 2);
const time = value => typeof value === 'number' ? new Date(value * 1000).toISOString() : '-';
const token = () => crypto.randomUUID();

// A paged list with its own error state, so a failure in one section stays
// visible while another section succeeds.
function usePagedList(request, region, base, member, extra) {
  const [state, setState] = useState({items: [], tokens: [''], index: 0, next: '', error: null, loading: false});
  const load = async (index, tokens) => {
    setState(s => ({...s, loading: true, error: null}));
    try {
      const page = await fetchPage(request, region, base, member, tokens[index], extra);
      setState({items: page.items, tokens: nextPage(tokens, index, page.next), index, next: page.next, error: null, loading: false});
    } catch (error) {
      setState(s => ({...s, loading: false, error: error.message}));
    }
  };
  return [state, load];
}

export default function GreengrassV2({region, request, onPending}) {
  const {t} = useLocale();
  const [writing, setWriting] = useState(false);
  const [notice, setNotice] = useState({});
  const [recipe, setRecipe] = useState(sampleRecipe);
  const [deployment, setDeployment] = useState({target: '', name: '', components: ''});
  const [chosen, setChosen] = useState(null);
  const [versions, setVersions] = useState({arn: null, items: [], error: null});
  const history = useMemo(() => ({historyFilter: 'ALL'}), []);
  const [components, loadComponents] = usePagedList(request, region, '/greengrass/v2/components', 'components', {});
  const [deployments, loadDeployments] = usePagedList(request, region, '/greengrass/v2/deployments', 'deployments', history);
  const [cores, loadCores] = usePagedList(request, region, '/greengrass/v2/coreDevices', 'coreDevices', {});
  const loader = useRef(null);
  if (!loader.current) loader.current = versionLoader(request, region, (arn, items, error) => setVersions({arn, items, error}));
  useEffect(() => {
    loadComponents(0, ['']); loadDeployments(0, ['']); loadCores(0, ['']);
    return () => loader.current.abort();
  }, []);
  // One write at a time; the section that started it reports its own outcome.
  async function write(section, work, done) {
    if (writing) return;
    setWriting(true); onPending(true); setNotice(n => ({...n, [section]: null}));
    try {
      await work();
      setNotice(n => ({...n, [section]: {type: 'success', message: done}}));
    } catch (error) {
      setNotice(n => ({...n, [section]: {type: 'error', message: error.message}}));
    } finally {
      setWriting(false); onPending(false);
    }
  }
  function select(arn) {
    // A write in flight keeps the current choice until it ends.
    if (writing) return;
    setChosen(arn);
    loader.current.select(arn);
  }
  const shownVersions = versions.arn === chosen ? versions : {arn: chosen, items: [], error: null};
  const pager = (list, load) => <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={list.loading || list.index === 0} onClick={() => load(list.index - 1, list.tokens)}>{t('Previous page', '前のページ')}</Button>
    <Button disabled={list.loading || !list.next} onClick={() => load(list.index + 1, list.tokens)}>{t('Next page', '次のページ')}</Button>
    <Button disabled={list.loading} onClick={() => load(list.index, list.tokens)}>{t('Refresh', '更新')}</Button>
  </SpaceBetween>;
  const status = section => notice[section] && <Alert type={notice[section].type}>{notice[section].message}</Alert>;
  const failed = list => list.error && <Alert type="error">{list.error}</Alert>;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Private component versions created from inline recipes. Artifacts, Lambda imports and AWS-provided public components are not available.', 'インラインレシピから作成したプライベートコンポーネントのバージョンです。アーティファクト、Lambda からの作成、AWS 提供のパブリックコンポーネントは使えません。')}>{t('Components', 'コンポーネント')}</Header>}>
      <SpaceBetween size="m">
        {failed(components)}
        <SelectableTable label={t('Components', 'コンポーネント')} rowName={c => c.componentName}
          items={components.items} trackBy="arn" loading={components.loading} loadingText={t('Loading', '読み込み中')}
          selectedItems={components.items.filter(c => c.arn === chosen)}
          onSelectionChange={({detail}) => select(detail.selectedItems[0]?.arn || null)}
          empty={<Box textAlign="center">{t('No components', 'コンポーネントがありません')}</Box>}
          header={<Header counter={'(' + components.items.length + (components.next ? '+' : '') + ')'}>ListComponents</Header>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 200, cell: c => c.componentName},
            {id: 'latest', header: t('Latest version', '最新バージョン'), minWidth: 120, cell: c => c.latestVersion?.componentVersion || '-'},
            {id: 'publisher', header: t('Publisher', '発行者'), minWidth: 120, cell: c => c.latestVersion?.publisher || '-'},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: c => time(c.latestVersion?.creationTimestamp)}]}/>
        {pager(components, loadComponents)}
        {chosen && <SpaceBetween size="s">
          <Header variant="h3">{t('Versions of ', 'バージョン: ') + chosen}</Header>
          {shownVersions.error && <Alert type="error">{shownVersions.error}</Alert>}
          <Table items={shownVersions.items} trackBy="arn" empty={<Box textAlign="center">{t('No versions', 'バージョンがありません')}</Box>}
            columnDefinitions={[
              {id: 'version', header: t('Version', 'バージョン'), minWidth: 120, cell: v => v.componentVersion},
              {id: 'arn', header: 'ARN', minWidth: 320, cell: v => v.arn},
              {id: 'delete', header: '', minWidth: 120, cell: v => <Button disabled={writing} onClick={() => write('components', async () => {
                await send(request, region, componentPath(v.arn), 'DELETE');
                await loadComponents(0, ['']);
                if (loader.current.selected() === chosen) await loader.current.select(chosen);
              }, t('Component version deleted', 'コンポーネントのバージョンを削除しました'))}>{t('Delete', '削除')}</Button>}]}/>
        </SpaceBetween>}
        {status('components')}
        <FormField label={t('Recipe (JSON or YAML)', 'レシピ (JSON または YAML)')} constraintText={t('At most 16 KB. RecipeFormatVersion 2020-01-25.', '最大 16 KB。RecipeFormatVersion は 2020-01-25。')}>
          <Textarea rows={10} value={recipe} disabled={writing} onChange={({detail}) => setRecipe(detail.value)}/>
        </FormField>
        <Button variant="primary" disabled={writing || !recipe.trim()} onClick={() => write('components', async () => {
          await send(request, region, '/greengrass/v2/createComponentVersion', 'POST', {...recipeBody(recipe), clientToken: token()});
          await loadComponents(0, ['']);
        }, t('Component version created', 'コンポーネントのバージョンを作成しました'))}>CreateComponentVersion</Button>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('No device runs a deployment: a deployment stays ACTIVE until it is canceled or replaced, and no IoT job is created.', 'デプロイを実行するデバイスはありません。キャンセルまたは置き換えまで ACTIVE のままで、IoT ジョブは作成されません。')}>{t('Deployments', 'デプロイ')}</Header>}>
      <SpaceBetween size="m">
        {failed(deployments)}
        <Table items={deployments.items} trackBy="deploymentId" loading={deployments.loading} loadingText={t('Loading', '読み込み中')}
          empty={<Box textAlign="center">{t('No deployments', 'デプロイがありません')}</Box>}
          header={<Header counter={'(' + deployments.items.length + (deployments.next ? '+' : '') + ')'}>ListDeployments (ALL)</Header>}
          columnDefinitions={[
            {id: 'id', header: t('Deployment ID', 'デプロイ ID'), minWidth: 280, cell: d => d.deploymentId},
            {id: 'target', header: t('Target', 'ターゲット'), minWidth: 260, cell: d => d.targetArn},
            {id: 'revision', header: t('Revision', 'リビジョン'), minWidth: 90, cell: d => d.revisionId},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: d => d.deploymentStatus},
            {id: 'latest', header: t('Latest', '最新'), minWidth: 80, cell: d => d.isLatestForTarget ? t('Yes', 'はい') : t('No', 'いいえ')},
            {id: 'actions', header: '', minWidth: 200, cell: d => <SpaceBetween direction="horizontal" size="xs">
              <Button disabled={writing || d.deploymentStatus !== 'ACTIVE'} onClick={() => write('deployments', async () => {
                await send(request, region, deploymentPath(d.deploymentId, '/cancel'), 'POST', {});
                await loadDeployments(deployments.index, deployments.tokens);
              }, t('Deployment canceled', 'デプロイをキャンセルしました'))}>{t('Cancel', 'キャンセル')}</Button>
              <Button disabled={writing || d.deploymentStatus === 'ACTIVE'} onClick={() => write('deployments', async () => {
                await send(request, region, deploymentPath(d.deploymentId), 'DELETE');
                await loadDeployments(0, ['']);
              }, t('Deployment deleted', 'デプロイを削除しました'))}>{t('Delete', '削除')}</Button>
            </SpaceBetween>}]}/>
        {pager(deployments, loadDeployments)}
        {status('deployments')}
        <FormField label={t('Target thing or thing group ARN', 'ターゲットのモノまたはモノのグループの ARN')} description={t('It must exist in AWS IoT in this Region.', 'このリージョンの AWS IoT に存在する必要があります。')}>
          <Input value={deployment.target} disabled={writing} placeholder={'arn:aws:iot:' + region + ':000000000000:thinggroup/MyGroup'} onChange={({detail}) => setDeployment(d => ({...d, target: detail.value}))}/>
        </FormField>
        <FormField label={t('Deployment name', 'デプロイ名')}><Input value={deployment.name} disabled={writing} onChange={({detail}) => setDeployment(d => ({...d, name: detail.value}))}/></FormField>
        <FormField label={t('Components (name=version per line)', 'コンポーネント (1 行に name=version)')}>
          <Textarea rows={3} value={deployment.components} disabled={writing} onChange={({detail}) => setDeployment(d => ({...d, components: detail.value}))}/>
        </FormField>
        <Button variant="primary" disabled={writing || !deployment.target.trim()} onClick={() => write('deployments', async () => {
          await send(request, region, '/greengrass/v2/deployments', 'POST', {...deploymentBody(deployment), clientToken: token()});
          await loadDeployments(0, ['']);
        }, t('Deployment created', 'デプロイを作成しました'))}>CreateDeployment</Button>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('Synthetic core devices that the simulator operator reported. No Greengrass nucleus runs and no deployment is delivered to them.', 'シミュレーターの運営者が報告した合成のコアデバイスです。Greengrass nucleus は動作せず、デプロイは届きません。')}>{t('Core devices', 'コアデバイス')}</Header>}>
      <SpaceBetween size="m">
        {failed(cores)}
        <Table items={cores.items} trackBy="coreDeviceThingName" loading={cores.loading} loadingText={t('Loading', '読み込み中')}
          empty={<Box textAlign="center">{t('No core devices', 'コアデバイスがありません')}</Box>}
          header={<Header counter={'(' + cores.items.length + (cores.next ? '+' : '') + ')'}>ListCoreDevices</Header>}
          columnDefinitions={[
            {id: 'name', header: t('Thing name', 'モノの名前'), minWidth: 200, cell: c => c.coreDeviceThingName},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: c => c.status || '-'}]}/>
        {pager(cores, loadCores)}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
